import Foundation
import CryptoKit
#if os(iOS)
import DeviceCheck
#endif

// The native caller keeps the key identifier and handoff receipt in protected
// storage. Neither the App Attest material nor the APNs proof leaves Swift
// through the web bridge.
@MainActor
final class AppleReminderExchange {
    struct AppAttest {
        var generate: () async throws -> String
        var attest: (_ key: String, _ hash: Data) async throws -> Data
        var assert: (_ key: String, _ hash: Data) async throws -> Data
    }

    struct Reply {
        let status: Int
        let body: Data
    }

    struct Rejected: Error {
        let status: Int
    }

    enum EnrollmentFailure: Error {
        case appleUnavailable
        case replaceUnsubmittedKey
    }

    struct PendingEnrollment: Codable {
        fileprivate let scope: String
        fileprivate let bootstrap: String
        fileprivate let clientDataHash: Data
        fileprivate let lease: AppleReminderLease
        fileprivate let receipt: String

        fileprivate func current(in scope: String, at now: TimeInterval) -> Bool {
            self.scope == scope && lease.current(at: now)
        }
    }

    private enum Operation: String, Encodable {
        case enroll, prepare, issue, complete, status, reserve, register
        case recoverEnrollment = "recover-enroll"
        case cancelTransfer = "cancel-transfer"
    }

    private struct Request: Encodable {
        var operation: Operation?
        var bootstrap: String?
        var attestation: Data?
        var ticket: String?
        var attempt: String?
        var proof: Data?
        var callbackDigest: String?
        var permit: String?
        var callback: String?
        var enrollmentKey: String?
        var receipt: String?
        var recoveryProof: String?
        var sourceReference: String?
        var destinationReference: String?
    }

    private struct Bootstrap: Decodable {
        let bootstrap: String
        let clientDataHash: Data
        let expiresAt: Int64
        let serverTime: Int64
        let enrollmentReceipt: String?
    }

    struct Preparation: Decodable {
        let ticket: String
        let sourceReference: String
    }

    struct Confirmation: Decodable {
        let confirmed: Bool
        let sourceReference: String?
    }
    private struct EnrollmentResult: Decodable { let enrolled: Bool }
    private struct CancelResult: Decodable { let sameFamily: Bool }
    private struct Registration: Decodable {
        let permit: String
        let expiresAt: Int64
        let serverTime: Int64
    }

    private let lane: String
    private let enrollmentScope: String
    private let appAttest: AppAttest
    private let uptime: () -> TimeInterval
    private let checkCurrent: () async throws -> Void
    private let post: (String, Data) async throws -> Reply
    private var exchanging = false

    init(lane: String, enrollmentScope: String? = nil, appAttest: AppAttest, uptime: @escaping () -> TimeInterval,
         checkCurrent: @escaping () async throws -> Void,
         post: @escaping (String, Data) async throws -> Reply) {
        self.lane = lane
        self.enrollmentScope = enrollmentScope ?? lane
        self.appAttest = appAttest
        self.uptime = uptime
        self.checkCurrent = checkCurrent
        self.post = post
    }

    func newKey() async throws -> String {
        try await requireCurrent()
        let key = try await appAttest.generate()
        try await requireCurrent()
        _ = try Self.keyBytes(key)
        return key
    }

    func enroll(_ key: String, pending: PendingEnrollment? = nil,
                saveChallenge: (PendingEnrollment) throws -> Void = { _ in },
                beforeSubmit: () throws -> Void = {}) async throws {
        guard !exchanging else { throw AppleReminderProofError.unavailable }
        exchanging = true
        defer { exchanging = false }
        let keyID = try Self.keyBytes(key)
        let enrollmentKey = Self.hex(keyID)
        try await requireCurrent()

        let enrollment: PendingEnrollment
        if let pending {
            guard pending.current(in: enrollmentScope, at: uptime()) else {
                throw EnrollmentFailure.replaceUnsubmittedKey
            }
            enrollment = pending
        } else {
            let started = uptime()
            let challenge = try await bootstrap(.enroll, fields: Request(enrollmentKey: enrollmentKey), started: started)
            guard let receipt = challenge.enrollmentReceipt, receipt.utf8.count <= 344,
                  let opaque = Data(base64Encoded: receipt), (32...256).contains(opaque.count),
                  opaque.base64EncodedString() == receipt else {
                throw AppleReminderProofError.unavailable
            }
            enrollment = PendingEnrollment(scope: enrollmentScope, bootstrap: challenge.bootstrap,
                                           clientDataHash: challenge.clientDataHash,
                                           lease: try AppleReminderLease(serverTime: challenge.serverTime,
                                                                        expiresAt: challenge.expiresAt,
                                                                        maximum: 90, started: started),
                                           receipt: receipt)
            try await requireCurrent()
            try saveChallenge(enrollment)
        }

        let evidence = try await appAttest.attest(key, enrollment.clientDataHash)
        try await requireCurrent()
        guard !evidence.isEmpty, evidence.count <= 16 * 1024 - keyID.count,
              enrollment.current(in: enrollmentScope, at: uptime()) else {
            throw EnrollmentFailure.replaceUnsubmittedKey
        }
        // After this durable marker, the app cannot assume the server missed
        // the enrollment. Prove the same key before creating new authority.
        try beforeSubmit()
        _ = try await send(.enroll, request: Request(bootstrap: enrollment.bootstrap,
                                                   attestation: keyID + evidence, enrollmentKey: enrollmentKey), expecting: 204)
    }

    func recoverEnrollment(_ key: String, pending: PendingEnrollment) async throws -> Bool {
        guard !exchanging else { throw AppleReminderProofError.unavailable }
        exchanging = true
        defer { exchanging = false }
        try await requireCurrent()
        let result = try await send(.recoverEnrollment, request: Request(bootstrap: pending.bootstrap,
                                    enrollmentKey: Self.hex(try Self.keyBytes(key)), receipt: pending.receipt), expecting: 200)
        return try JSONDecoder().decode(EnrollmentResult.self, from: result).enrolled
    }

    func prepare(_ key: String) async throws -> Preparation {
        let reply = try await exchange(.prepare, key: key, expecting: 201)
        let preparation = try JSONDecoder().decode(Preparation.self, from: reply.body)
        guard Self.hex(preparation.ticket, count: 64), Self.validSourceReference(preparation.sourceReference)
        else { throw AppleReminderProofError.unavailable }
        return preparation
    }

    func issue(_ key: String, ticket: String) async throws -> AppleReminderChallenge {
        guard Self.hex(ticket, count: 64) else { throw AppleReminderProofError.unavailable }
        let reply = try await exchange(.issue, key: key, fields: Request(ticket: ticket), expecting: 200)
        return try AppleReminderChallenge(data: reply.body, lane: lane, started: reply.sentAt, uptime: uptime())
    }

    func issue(_ key: String, sourceReference: String, priorAttempt: String?) async throws -> AppleReminderChallenge {
        guard Self.validSourceReference(sourceReference),
              priorAttempt.map({ Self.hex($0, count: 32) }) ?? true
        else { throw AppleReminderProofError.unavailable }
        let reply = try await exchange(.issue, key: key, fields: Request(attempt: priorAttempt, sourceReference: sourceReference), expecting: 200)
        return try AppleReminderChallenge(data: reply.body, lane: lane, started: reply.sentAt, uptime: uptime())
    }

    func complete(_ key: String, response: AppleReminderChallenge.Response) async throws {
        guard Self.hex(response.attempt, count: 32), response.proof.count == 32
        else { throw AppleReminderProofError.unavailable }
        _ = try await exchange(.complete, key: key,
                               fields: Request(attempt: response.attempt, proof: response.proof), expecting: 204)
    }

    func cancelTransfer(_ key: String, attempt: String, sourceReference: String, destinationReference: String) async throws -> Bool {
        guard Self.hex(attempt, count: 32), Self.validSourceReference(sourceReference), Self.validSourceReference(destinationReference)
        else { throw AppleReminderProofError.unavailable }
        let reply = try await exchange(.cancelTransfer, key: key,
                                      fields: Request(attempt: attempt, sourceReference: sourceReference,
                                                      destinationReference: destinationReference), expecting: 200)
        return try JSONDecoder().decode(CancelResult.self, from: reply.body).sameFamily
    }

    // Use this readback with a fresh bootstrap if the commit response is lost.
    // The caller retains the original attempt until it is safely reconciled.
    func confirmed(_ key: String, attempt: String, recoveryProof: String? = nil, callback: Data? = nil) async throws -> Confirmation {
        guard Self.hex(attempt, count: 32) else { throw AppleReminderProofError.unavailable }
        var fields = Request(attempt: attempt)
        if let recoveryProof {
            guard Self.hex(recoveryProof, count: 64), let callback else { throw AppleReminderProofError.unavailable }
            fields.callbackDigest = try Self.callbackDigest(callback)
            fields.recoveryProof = recoveryProof
        }
        let reply = try await exchange(.status, key: key, fields: fields, expecting: 200)
        let result = try JSONDecoder().decode(Confirmation.self, from: reply.body)
        if let source = result.sourceReference {
            guard result.confirmed, Self.validSourceReference(source) else { throw AppleReminderProofError.unavailable }
        }
        return result
    }

    // A prior or unclassified callback is denied at reserve. The token stays
    // inside native memory until the server has reserved this exact digest.
    func registerFresh(_ key: String, callback: Data) async throws {
        let digest = try Self.callbackDigest(callback)
        let reserved = try await exchange(.reserve, key: key, fields: Request(callbackDigest: digest), expecting: 201)
        let grant = try JSONDecoder().decode(Registration.self, from: reserved.body)
        guard Self.hex(grant.permit, count: 64) else { throw AppleReminderProofError.unavailable }
        let lease = try AppleReminderLease(serverTime: grant.serverTime, expiresAt: grant.expiresAt,
                                           maximum: 60, started: reserved.sentAt)
        let token = callback.map { String(format: "%02x", $0) }.joined()
        _ = try await exchange(.register, key: key,
                               fields: Request(callbackDigest: digest, permit: grant.permit),
                               callback: token, registrationLease: lease, expecting: 204)
    }

    private func requireCurrent() async throws {
        try Task.checkCancellation()
        guard lane == "app" || lane == "public-app" else { throw AppleReminderProofError.unavailable }
        try await checkCurrent()
        try Task.checkCancellation()
    }

    private func exchange(_ operation: Operation, key: String, fields: Request = Request(),
                          callback: String? = nil, registrationLease: AppleReminderLease? = nil,
                          expecting status: Int) async throws -> (body: Data, sentAt: TimeInterval) {
        guard !exchanging else { throw AppleReminderProofError.unavailable }
        exchanging = true
        defer { exchanging = false }

        let keyID = try Self.keyBytes(key)
        try await requireCurrent()
        let bootstrapSent = uptime()
        guard registrationLease?.current(at: bootstrapSent) != false else { throw AppleReminderProofError.unavailable }
        let challenge = try await bootstrap(operation, fields: fields, started: bootstrapSent)
        let lease = try AppleReminderLease(serverTime: challenge.serverTime, expiresAt: challenge.expiresAt,
                                           maximum: 90, started: bootstrapSent)

        try await requireCurrent()
        var optedIn = Data("mychef-apns-opt-in-v1\u{0}".utf8)
        optedIn.append(challenge.clientDataHash)
        let object = try await appAttest.assert(key, Data(SHA256.hash(data: optedIn)))
        try await requireCurrent()
        guard !object.isEmpty, object.count <= 16 * 1024 - keyID.count else { throw AppleReminderProofError.unavailable }

        var request = fields
        request.bootstrap = challenge.bootstrap
        request.attestation = keyID + object
        request.callback = callback
        let sentAt = uptime()
        guard lease.current(at: sentAt), registrationLease?.current(at: sentAt) != false
        else { throw AppleReminderProofError.unavailable }
        return (try await send(operation, request: request, expecting: status), sentAt)
    }

    private func bootstrap(_ operation: Operation, fields: Request, started: TimeInterval) async throws -> Bootstrap {
        var request = fields
        request.operation = operation
        let reply = try await post("/api/native/app/v1/planning-reminders/apple/bootstrap", JSONEncoder().encode(request))
        guard reply.status == 201, reply.body.count <= 4096 else { throw AppleReminderProofError.unavailable }
        let challenge = try JSONDecoder().decode(Bootstrap.self, from: reply.body)
        let lease = try AppleReminderLease(serverTime: challenge.serverTime, expiresAt: challenge.expiresAt,
                                           maximum: 90, started: started)
        guard Self.hex(challenge.bootstrap, count: 32), challenge.clientDataHash.count == 32,
              lease.current(at: uptime()) else { throw AppleReminderProofError.unavailable }
        return challenge
    }

    private func send(_ operation: Operation, request: Request, expecting status: Int) async throws -> Data {
        let result = try await post("/api/native/app/v1/planning-reminders/apple/" + operation.rawValue,
                                    JSONEncoder().encode(request))
        try await requireCurrent()
        guard result.status == status else { throw Rejected(status: result.status) }
        guard result.body.count <= 4096, status != 204 || result.body.isEmpty
        else { throw AppleReminderProofError.unavailable }
        return result.body
    }

    private static func keyBytes(_ key: String) throws -> Data {
        guard key.utf8.count == 44, let data = Data(base64Encoded: key), data.count == 32,
              data.base64EncodedString() == key, data.contains(where: { $0 != 0 })
        else { throw AppleReminderProofError.unavailable }
        return data
    }

    private static func hex(_ value: String, count: Int) -> Bool {
        value.utf8.count == count && value.utf8.allSatisfy {
            (48...57).contains($0) || (97...102).contains($0)
        }
    }

    private static func hex(_ bytes: Data) -> String {
        bytes.map { String(format: "%02x", $0) }.joined()
    }

    static func validSourceReference(_ value: String) -> Bool {
        guard value.utf8.count <= 684, let data = Data(base64Encoded: value),
              (32...512).contains(data.count) else { return false }
        return data.base64EncodedString() == value
    }

    private static func callbackDigest(_ callback: Data) throws -> String {
        guard (16...256).contains(callback.count) else { throw AppleReminderProofError.unavailable }
        var transcript = Data("mychef-apns-callback-v1\u{0}".utf8)
        transcript.append(callback)
        return hex(Data(SHA256.hash(data: transcript)))
    }
}

#if os(iOS)
extension AppleReminderExchange {
    // Bind to the installed app and its configured lane when a native
    // coordinator starts an operation. The coordinator must supply its live
    // session fence and capture the current APNs registration generation.
    static func connected(origin: String, lane: String, bearer: String, generation: UUID,
                          requireSession: @escaping () throws -> Void) async throws -> (AppleReminderExchange, AppleReminderAccount) {
        guard lane == "app" || lane == "public-app",
              let exactOrigin = NativeAppIdentity.apiOrigin(bundle: Bundle.main.bundleIdentifier,
                                                            lane: lane, value: origin),
              hex(bearer, count: 64)
        else { throw AppleReminderProofError.unavailable }
        let transport = AppleReminderTransport(origin: exactOrigin, bearer: bearer)
        let checkCurrent = { @MainActor in
            try requireSession()
            try await NativeRuntime.shared.requireAppleReminderConsent(generation: generation)
            try requireSession()
        }
        try await checkCurrent()
        let account = try await transport.account()
        try await checkCurrent()
        let scope = Data(SHA256.hash(data: Data((exactOrigin + "\u{0}" + lane + "\u{0}" + bearer).utf8))).base64EncodedString()
        return (AppleReminderExchange(lane: lane, enrollmentScope: scope, appAttest: try AppAttest.device(),
                                      uptime: AppleReminderLease.continuousTime, checkCurrent: checkCurrent,
                                      post: { path, body in try await transport.post(path: path, body: body) }), account)
    }
}

private final class AppleReminderTransport {
    private let origin: String
    private let bearer: String
    private let session: URLSession

    init(origin: String, bearer: String) {
        self.origin = origin
        self.bearer = bearer
        let config = URLSessionConfiguration.ephemeral
        config.httpCookieStorage = nil
        config.httpShouldSetCookies = false
        config.urlCredentialStorage = nil
        config.urlCache = nil
        config.timeoutIntervalForRequest = 15
        config.timeoutIntervalForResource = 20
        session = URLSession(configuration: config, delegate: NativeNoRedirectHTTPDelegate(), delegateQueue: nil)
    }

    deinit { session.invalidateAndCancel() }

    func post(path: String, body: Data) async throws -> AppleReminderExchange.Reply {
        let (response, data) = try await send(path: path, body: body, limit: 4096)
        return .init(status: response.statusCode, body: data)
    }

    func account() async throws -> AppleReminderAccount {
        let (response, data) = try await send(path: "/api/native/app/v1/profile", body: nil, limit: 32768)
        guard response.statusCode == 200 else { throw AppleReminderExchange.Rejected(status: response.statusCode) }
        let account = try JSONDecoder().decode(AppleReminderAccount.self, from: data)
        guard account.valid, response.value(forHTTPHeaderField: "X-MyChef-User") == account.id
        else { throw AppleReminderProofError.unavailable }
        return account
    }

    private func send(path: String, body: Data?, limit: Int) async throws -> (HTTPURLResponse, Data) {
        try Task.checkCancellation()
        guard let url = URL(string: origin + path) else { throw AppleReminderProofError.unavailable }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 15)
        request.httpMethod = body == nil ? "GET" : "POST"
        request.httpShouldHandleCookies = false
        request.setValue("no-store", forHTTPHeaderField: "Cache-Control")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        if body != nil { request.setValue("application/json", forHTTPHeaderField: "Content-Type") }
        request.setValue("Bearer " + bearer, forHTTPHeaderField: "Authorization")
        request.httpBody = body
        let (bytes, result) = try await session.bytes(for: request)
        guard let response = result as? HTTPURLResponse, response.url == url,
              !(300...399).contains(response.statusCode), response.expectedContentLength <= Int64(limit)
        else { throw AppleReminderProofError.unavailable }
        var data = Data()
        for try await byte in bytes {
            guard data.count < limit else { throw AppleReminderProofError.unavailable }
            data.append(byte)
        }
        return (response, data)
    }
}

extension AppleReminderExchange.AppAttest {
    @MainActor static func device() throws -> Self {
        let service = DCAppAttestService.shared
        guard service.isSupported else { throw AppleReminderProofError.unavailable }
        return Self(
            generate: { try await service.generateKey() },
            attest: { key, hash in
                do {
                    return try await service.attestKey(key, clientDataHash: hash)
                } catch let error as DCError where error.code == .serverUnavailable {
                    throw AppleReminderExchange.EnrollmentFailure.appleUnavailable
                } catch {
                    throw AppleReminderExchange.EnrollmentFailure.replaceUnsubmittedKey
                }
            },
            assert: { key, hash in try await service.generateAssertion(key, clientDataHash: hash) }
        )
    }
}
#endif
