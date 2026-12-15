import Foundation
import CryptoKit
#if os(iOS)
import Security
#endif

struct AppleReminderAccount: Decodable {
    let id: String
    let accountInstance: String

    var valid: Bool {
        id.range(of: #"\A[1-9][0-9]{0,18}\z"#, options: .regularExpression) != nil &&
        accountInstance.range(of: #"\A[a-f0-9]{32}\z"#, options: .regularExpression) != nil
    }
}

enum AppleReminderLane: String, Codable {
    case pilot = "app"
    case publicApp = "public-app"

    var opposite: Self { self == .pilot ? .publicApp : .pilot }

    static func registrationPath(_ path: String, lane: String) -> Bool {
        switch AppleReminderLane(rawValue: lane) {
        case .pilot: return path == "/api/native/v1/planning-reminders/installation"
        case .publicApp: return path == "/api/native/v1/ordinary/planning-reminders/installation"
        case nil: return false
        }
    }
}

struct AppleReminderRecord: Codable {
    struct Enrollment: Codable {
        let lane: AppleReminderLane
        let callbackDigest: Data
        var ticket: String?
        var attempt: String?
        var recoveryProof: String?
        var sourceReference: String?
        var destinationReference: String?
    }

    let key: String
    var enrolled = false
    var pendingEnrollment: AppleReminderExchange.PendingEnrollment?
    var enrollmentSubmitted: Bool?
    var installation: Enrollment?
}

@MainActor
struct AppleReminderCoordinator {
    let exchange: AppleReminderExchange
    let read: () throws -> AppleReminderRecord?
    let save: (AppleReminderRecord) throws -> Void
    let requireCurrent: () throws -> Void
    let uptime: () -> TimeInterval

    func sync(lane: AppleReminderLane, callback: Data, explicitConsent: Bool) async throws {
        try requireCurrent()
        let digest = Data(SHA256.hash(data: callback))
        var record: AppleReminderRecord
        if let stored = try read() {
            record = stored
        } else {
            record = AppleReminderRecord(key: try await exchange.newKey())
            try requireCurrent()
            try save(record)
        }
        if !record.enrolled, record.enrollmentSubmitted != true {
            do {
                try await exchange.enroll(record.key, pending: record.pendingEnrollment, saveChallenge: { challenge in
                    try requireCurrent()
                    record.pendingEnrollment = challenge
                    try save(record)
                }, beforeSubmit: {
                    try requireCurrent()
                    var submitted = record
                    submitted.enrollmentSubmitted = true
                    try save(submitted)
                    record = submitted
                })
                try requireCurrent()
                record.enrolled = true
                record.pendingEnrollment = nil
                record.enrollmentSubmitted = nil
                try save(record)
            } catch AppleReminderExchange.EnrollmentFailure.replaceUnsubmittedKey where record.enrollmentSubmitted != true {
                try await replaceEnrollmentKey()
            } catch {
                try requireCurrent()
                // An Apple outage before submission retains the exact key and
                // hash. A lost app-server reply goes through scoped recovery.
                guard record.enrollmentSubmitted == true else { throw error }
            }
        }
        if record.enrollmentSubmitted == true {
            guard let pending = record.pendingEnrollment else { throw AppleReminderProofError.unavailable }
            let enrolled = try await exchange.recoverEnrollment(record.key, pending: pending)
            if !enrolled {
                try await replaceEnrollmentKey()
            }
            try requireCurrent()
            record.enrolled = true
            record.pendingEnrollment = nil
            record.enrollmentSubmitted = nil
            try save(record)
        }

        var reverseReference: String?
        var prepareReverse = true
        if let previous = record.installation, previous.lane == lane, previous.callbackDigest == digest,
           let attempt = previous.attempt, let from = previous.sourceReference, let future = previous.destinationReference {
            let cancelledInSameFamily: Bool?
            do {
                // Reopening an enrolled original build can settle an
                // uncommitted attempt without asking for a second opt-in.
                cancelledInSameFamily = try await exchange.cancelTransfer(record.key, attempt: attempt, sourceReference: from,
                                                                          destinationReference: future)
            } catch let failure as AppleReminderExchange.Rejected where failure.status == 403 {
                cancelledInSameFamily = nil
            }
            if let sameFamily = cancelledInSameFamily {
                if sameFamily {
                    reverseReference = from
                } else {
                    // This is the original lane. The signed reservation
                    // checks current ownership again before using its callback.
                    guard explicitConsent else { throw AppleReminderProofError.unavailable }
                    try requireCurrent()
                    record.installation = .init(lane: lane, callbackDigest: digest, sourceReference: from)
                    try save(record)
                    try await exchange.registerFresh(record.key, callback: callback)
                }
            } else {
                // A failed cancellation alone grants nothing. A real inverse
                // still requires explicit opt-in and the exact durable commit.
                guard explicitConsent else { throw AppleReminderProofError.unavailable }
                let reverse = try await exchange.issue(record.key, sourceReference: future, priorAttempt: nil)
                let source = AppleReminderRecord.Enrollment(lane: lane.opposite, callbackDigest: digest, sourceReference: future)
                reverseReference = try await commit(reverse, record: record, source: source, callback: callback)
            }
            prepareReverse = reverseReference == nil
        } else if let previous = record.installation, previous.lane != lane, previous.callbackDigest == digest {
            let confirmation = try await confirmPending(previous, key: record.key, callback: callback)
            if let confirmation, confirmation.confirmed {
                // This read can recover the reverse reference after a crash.
                // It does not open a transfer challenge.
                reverseReference = confirmation.sourceReference
                prepareReverse = reverseReference == nil && explicitConsent
            } else {
                guard explicitConsent else { throw AppleReminderProofError.unavailable }
                let challenge: AppleReminderChallenge
                if let source = previous.sourceReference {
                    challenge = try await exchange.issue(record.key, sourceReference: source, priorAttempt: previous.attempt)
                } else if let ticket = previous.ticket {
                    challenge = try await exchange.issue(record.key, ticket: ticket)
                } else {
                    throw AppleReminderProofError.unavailable
                }
                reverseReference = try await commit(challenge, record: record, source: previous, callback: callback)
                prepareReverse = false
            }
        } else {
            try await exchange.registerFresh(record.key, callback: callback)
        }

        try requireCurrent()
        record.enrolled = true
        record.enrollmentSubmitted = nil
        // Store the registered lane before preparing the reverse ticket. A
        // failure to prepare cannot make this callback look new on upgrade.
        record.installation = .init(lane: lane, callbackDigest: digest, sourceReference: reverseReference)
        try save(record)
        guard prepareReverse else { return }
        let preparation = try await exchange.prepare(record.key)
        try requireCurrent()
        record.installation?.ticket = preparation.ticket
        record.installation?.sourceReference = preparation.sourceReference
        try save(record)
    }

    private func commit(_ challenge: AppleReminderChallenge, record: AppleReminderRecord,
                        source: AppleReminderRecord.Enrollment, callback: Data) async throws -> String {
        guard let recovery = challenge.recoveryProof, let future = challenge.destinationReference,
              AppleReminderExchange.validSourceReference(future) else { throw AppleReminderProofError.unavailable }
        let response = try challenge.response(token: callback, uptime: uptime())
        if let prior = source.attempt, prior != response.attempt {
            guard source.sourceReference != nil, challenge.supersedes == prior
            else { throw AppleReminderProofError.unavailable }
        }
        try requireCurrent()
        var pending = record
        var origin = source
        origin.attempt = response.attempt
        origin.recoveryProof = recovery
        origin.destinationReference = future
        pending.installation = origin
        try save(pending)
        try await exchange.complete(record.key, response: response)
        return future
    }

    private func replaceEnrollmentKey() async throws -> Never {
        try requireCurrent()
        let replacement = try await exchange.newKey()
        try requireCurrent()
        try save(AppleReminderRecord(key: replacement))
        throw AppleReminderProofError.unavailable
    }

    private func confirmPending(_ previous: AppleReminderRecord.Enrollment, key: String, callback: Data) async throws -> AppleReminderExchange.Confirmation? {
        guard let attempt = previous.attempt else { return nil }
        do {
            return try await exchange.confirmed(key, attempt: attempt, recoveryProof: previous.recoveryProof, callback: callback)
        } catch let failure as AppleReminderExchange.Rejected where failure.status == 403 {
            // Missing receipt may mean the server never committed. Retry
            // against the same source ticket and match its original attempt.
            return nil
        }
    }
}

#if os(iOS)
// The App Attest identifier and transfer receipt are stored in the app's
// private Keychain access group. A backup-excluded installation marker
// prevents reviving state left by an uninstall on the same handset.
@MainActor
final class AppleReminderVault {
    private static let service = "dev.mychef.app.reminders.apple.v1"
    private let account: String
    private var serviceQuery: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: Self.service,
         kSecAttrSynchronizable as String: false]
    }
    private var query: [String: Any] {
        var item = serviceQuery
        item[kSecAttrAccount as String] = account
        return item
    }

    init(_ owner: AppleReminderAccount) throws {
        guard owner.valid else { throw AppleReminderProofError.unavailable }
        account = owner.accountInstance
        let manager = FileManager.default
        var directory = try manager.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                        appropriateFor: nil, create: true)
            .appendingPathComponent("MyChefAppleReminders", isDirectory: true)
        try manager.createDirectory(at: directory, withIntermediateDirectories: true,
                                    attributes: [.protectionKey: FileProtectionType.complete])
        var resources = URLResourceValues()
        resources.isExcludedFromBackup = true
        try directory.setResourceValues(resources)
        let marker = directory.appendingPathComponent("installation.v1")
        if !manager.fileExists(atPath: marker.path) {
            let removed = SecItemDelete(serviceQuery as CFDictionary)
            guard removed == errSecSuccess || removed == errSecItemNotFound
            else { throw AppleReminderProofError.unavailable }
            try Data([1]).write(to: marker, options: [.atomic, .completeFileProtection])
        }
    }

    func read() throws -> AppleReminderRecord? {
        var input = query
        input[kSecReturnData as String] = true
        input[kSecMatchLimit as String] = kSecMatchLimitOne
        var output: CFTypeRef?
        let status = SecItemCopyMatching(input as CFDictionary, &output)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = output as? Data, data.count <= 4096
        else { throw AppleReminderProofError.unavailable }
        return try JSONDecoder().decode(AppleReminderRecord.self, from: data)
    }

    func save(_ record: AppleReminderRecord) throws {
        let data = try JSONEncoder().encode(record)
        guard data.count <= 4096 else { throw AppleReminderProofError.unavailable }
        let content = [kSecValueData as String: data]
        let status = SecItemUpdate(query as CFDictionary, content as CFDictionary)
        if status == errSecItemNotFound {
            var input = query
            input[kSecValueData as String] = data
            input[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
            guard SecItemAdd(input as CFDictionary, nil) == errSecSuccess
            else { throw AppleReminderProofError.unavailable }
        } else if status != errSecSuccess {
            throw AppleReminderProofError.unavailable
        }
    }
}
#endif
