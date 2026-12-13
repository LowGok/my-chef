import Foundation
import CryptoKit
import Darwin
import DeviceCheck
import StoreKit

@MainActor
final class PublicAppleCheckout {
    enum Interval: String, Codable {
        case monthly, annual

        var price: Decimal {
            Decimal(self == .monthly ? 699 : 6990) / Decimal(100)
        }

        var unit: Product.SubscriptionPeriod.Unit {
            self == .monthly ? .month : .year
        }
    }

    struct DisplayedOffer: Codable, Equatable {
        let interval: Interval
        let priceMicros: Int
    }

    struct OfferedPlans {
        let ticket: String
        let offers: [DisplayedOffer]
    }

    private struct StoreTerm: Decodable {
        let interval: Interval
        let product: String
        let priceMicros: Int
    }

    private struct Terms: Decodable {
        let currency: String
        let storefront: String
        let group: String
        let offers: [StoreTerm]
    }

    private struct VerifiedOffer {
        let displayed: DisplayedOffer
        let product: Product
    }

    private struct Catalog {
        let identity: PublicAppleLaunchPermit.CatalogIdentity
        let offers: [VerifiedOffer]
    }

    private struct Rejected: Error {
        let status: Int
    }

    enum Result: String { case pending, refused }

    private enum Route: String {
        case offers = "offers"
        case context = "installation/context"
        case challenge = "installation/challenge"
        case enroll = "installation/enroll"
        case prepare = "prepare"
        case launch = "launch"
        case refusalChallenge = "refusal/challenge"
        case refusal = "refusal"
    }

    private struct Empty: Codable {}
    private struct Installation: Decodable {
        let slot: String
        let registered: Bool
    }
    private struct EnrollmentChallenge: Decodable {
        let slot: String
        let challenge: String
    }
    private struct Enrollment: Encodable {
        let challenge: String
        let keyId: String
        let proof: String
    }
    private struct Prepare: Encodable {
        let interval: Interval
        let product: String
        let group: String
    }
    private struct Quote: Decodable {
        let attemptId: String
        let binding: String
        let product: String
        let group: String
        let interval: Interval
        let challenge: String
    }
    private struct Launch: Encodable {
        let attemptId: String
        let challenge: String
        let proof: String
    }
    private struct RefusalRequest: Encodable {
        let attemptId: String
        let permit: String
    }
    private struct RefusalChallenge: Decodable {
        let challenge: String
    }
    private struct Refusal: Encodable {
        let attemptId: String
        let permit: String
        let challenge: String
        let proof: String
    }
    private struct Key {
        let nativeID: String
        let wireID: String
    }

    private let http: URLSession
    private var active = false
    private var latestOfferRead: UUID?
    private var selection: PublicAppleLaunchPermit.Selection?

    init(lane: String, origin: String) throws {
        guard NativeAppIdentity.isPublic(lane), origin == "https://mychef.dev",
              NativeAppIdentity.matches(bundle: Bundle.main.bundleIdentifier, lane: lane)
        else { throw PublicAppleLaunchPermit.Failure.unavailable }
        let configuration = URLSessionConfiguration.ephemeral
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.urlCredentialStorage = nil
        configuration.urlCache = nil
        configuration.requestCachePolicy = .reloadIgnoringLocalCacheData
        configuration.timeoutIntervalForRequest = 15
        configuration.timeoutIntervalForResource = 20
        http = URLSession(configuration: configuration, delegate: NativeNoRedirectHTTPDelegate(), delegateQueue: nil)
    }

    func availableOffers(bearer: String, owner: String, generation: UUID, isCurrent: @MainActor () -> Bool) async throws -> OfferedPlans? {
        typealias Permit = PublicAppleLaunchPermit
        guard !active else { return nil }
        let read = UUID()
        latestOfferRead = read
        selection = nil
        let catalog = try await verifiedCatalog(bearer: bearer, owner: owner, isCurrent: isCurrent)
        guard latestOfferRead == read, !active, isCurrent() else { throw Permit.Failure.unavailable }
        guard let catalog else { return nil }
        let snapshot = Permit.Selection(owner: owner, accessDigest: Data(SHA256.hash(data: Data(bearer.utf8))),
                                        generation: generation, catalog: catalog.identity)
        selection = snapshot
        return OfferedPlans(ticket: snapshot.ticket.uuidString.lowercased(), offers: catalog.offers.map(\.displayed))
    }

    func purchase(ticket: String, offer: DisplayedOffer, bearer: String, owner: String, generation: UUID,
                  isCurrentForeground: @MainActor () -> Bool) async throws -> Result {
        typealias Permit = PublicAppleLaunchPermit
        guard !active, isCurrentForeground(), let ticketID = Permit.canonicalUUID(ticket), let selection,
              selection.matches(ticket: ticketID, owner: owner, bearer: bearer, generation: generation)
        else { throw Permit.Failure.unavailable }
        self.selection = nil
        latestOfferRead = nil
        active = true
        defer { active = false }
        guard let catalog = try await verifiedCatalog(bearer: bearer, owner: owner, isCurrent: isCurrentForeground),
              catalog.identity == selection.catalog,
              let selected = catalog.offers.first(where: { $0.displayed == offer })
        else { throw Permit.Failure.unavailable }
        let product = selected.product
        let attest = DCAppAttestService.shared

        let files = try ProtectedAppleCheckoutFiles()
        let key = try await enroll(attest, files: files, bearer: bearer, owner: owner, isCurrent: isCurrentForeground)
        try Task.checkCancellation()
        guard isCurrentForeground() else { throw Permit.Failure.unavailable }
        let request = Prepare(interval: offer.interval, product: product.id, group: catalog.identity.group)
        let quote: Quote = try await decoded(.prepare, request, bearer: bearer, owner: owner)
        guard quote.product == product.id, quote.group == catalog.identity.group, quote.interval == offer.interval,
              let attempt = Permit.canonicalUUID(quote.attemptId),
              let binding = Permit.canonicalUUID(quote.binding),
              let challenge = Permit.decodeDigest(quote.challenge)
        else { throw Permit.Failure.unavailable }
        let clientHash = try Permit.assertionHash(attempt: attempt, binding: binding, interval: offer.interval.rawValue,
                                                  challenge: challenge)
        let assertion = try await attest.generateAssertion(key.nativeID, clientDataHash: clientHash)
        guard (1...1024).contains(assertion.count),
              let freshStorefront = await Storefront.current,
              freshStorefront.countryCode == "BEL", freshStorefront.id == catalog.identity.storefrontID,
              isCurrentForeground()
        else { throw Permit.Failure.unavailable }
        try Task.checkCancellation()

        let journal = files.journal
        guard try journal.read(attempt) == nil else { return .pending }
        let body = Launch(attemptId: quote.attemptId, challenge: quote.challenge, proof: Permit.encode(assertion))
        // Preserve the original attempt on a lost response or interruption.
        let launch = try Permit.Request(attempt: attempt, journal: journal, now: Self.now)
        do {
            let raw = try await post(.launch, body, bearer: bearer, owner: owner, status: 200)
            let receivedAt = Self.now()
            guard let object = try JSONSerialization.jsonObject(with: raw) as? [String: Any],
                  Set(object.keys) == Set(["permit", "millis"])
            else { return .pending }
            let grant = try JSONDecoder().decode(Permit.Grant.self, from: raw)
            let outcome = try await launch.invoke(grant: grant, now: Self.now, isCurrent: isCurrentForeground) {
                _ = try await product.purchase(options: [
                    .appAccountToken(binding),
                    .onStorefrontChange { _ in false }
                ])
                // Grant and StoreKit completion belong to the verified server
                // outcome. This path retains all unsettled attempts.
            }
            if outcome == .refusedBeforeInvocation {
                // The server started its permit before sending the response.
                // Waiting from receipt also covers uncertainty in transit time.
                let delay = try Permit.refusalDelay(received: receivedAt, now: Self.now(), millis: grant.millis)
                if delay > 0 { try await Task.sleep(nanoseconds: delay) }
                try await reportRefusal(quote: quote, attempt: attempt, binding: binding, permit: grant.permit,
                                        attest: attest, key: key, bearer: bearer, owner: owner, isCurrent: isCurrentForeground)
                return .refused
            }
        } catch {
            return .pending
        }
        return .pending
    }

    private func reportRefusal(quote: Quote, attempt: UUID, binding: UUID, permit: String,
                               attest: DCAppAttestService, key: Key, bearer: String, owner: String,
                               isCurrent: @MainActor () -> Bool) async throws {
        typealias Permit = PublicAppleLaunchPermit
        try Task.checkCancellation()
        guard isCurrent() else { throw Permit.Failure.unavailable }
        let request = RefusalRequest(attemptId: quote.attemptId, permit: permit)
        let reply: RefusalChallenge = try await decoded(.refusalChallenge, request, bearer: bearer, owner: owner)
        try Task.checkCancellation()
        guard isCurrent() else { throw Permit.Failure.unavailable }
        let clientHash = try Permit.refusalAssertionHash(attempt: attempt, binding: binding,
                                                        interval: quote.interval.rawValue, permit: permit,
                                                        challenge: reply.challenge)
        let assertion = try await attest.generateAssertion(key.nativeID, clientDataHash: clientHash)
        try Task.checkCancellation()
        guard (1...1024).contains(assertion.count), isCurrent() else { throw Permit.Failure.unavailable }
        let refusal = Refusal(attemptId: quote.attemptId, permit: permit, challenge: reply.challenge,
                              proof: Permit.encode(assertion))
        _ = try await post(.refusal, refusal, bearer: bearer, owner: owner, status: 204)
        try Task.checkCancellation()
        guard isCurrent() else { throw Permit.Failure.unavailable }
    }

    private func verifiedCatalog(bearer: String, owner: String, isCurrent: @MainActor () -> Bool) async throws -> Catalog? {
        typealias Permit = PublicAppleLaunchPermit
        try Task.checkCancellation()
        guard bearer.range(of: #"\A[a-f0-9]{64}\z"#, options: .regularExpression) != nil,
              owner.range(of: #"\A[1-9][0-9]{0,18}\z"#, options: .regularExpression) != nil,
              isCurrent() else { throw Permit.Failure.unavailable }
        guard DCAppAttestService.shared.isSupported, AppStore.canMakePayments else { return nil }

        let bytes: Data
        do {
            bytes = try await send(.offers, input: nil, bearer: bearer, owner: owner, status: 200)
        } catch let failure as Rejected where failure.status == 404 {
            return nil
        }
        let terms = try JSONDecoder().decode(Terms.self, from: bytes)
        guard terms.storefront == "BEL", terms.currency == "EUR",
              terms.group.range(of: #"\A[0-9]{1,32}\z"#, options: .regularExpression) != nil,
              terms.offers.map(\.interval) == [.monthly, .annual],
              Set(terms.offers.map(\.product)).count == 2,
              terms.offers.allSatisfy({ $0.product.range(of: #"\A[A-Za-z0-9_.-]{1,128}\z"#, options: .regularExpression) != nil })
        else { throw Permit.Failure.unavailable }
        try Task.checkCancellation()
        guard isCurrent() else { throw Permit.Failure.unavailable }
        guard let storefront = await Storefront.current, storefront.countryCode == "BEL" else { return nil }
        let products = try await Product.products(for: terms.offers.map(\.product))
        try Task.checkCancellation()
        guard isCurrent() else { throw Permit.Failure.unavailable }
        guard products.count == 2,
              let verifiedStorefront = await Storefront.current, verifiedStorefront.id == storefront.id,
              verifiedStorefront.countryCode == "BEL"
        else { return nil }
        guard isCurrent() else { throw Permit.Failure.unavailable }

        var offers: [VerifiedOffer] = []
        for term in terms.offers {
            let price = Decimal(term.priceMicros) / Decimal(1_000_000)
            guard price == term.interval.price,
                  let product = products.first(where: { $0.id == term.product }),
                  product.type == .autoRenewable, let subscription = product.subscription,
                  subscription.subscriptionGroupID == terms.group, subscription.introductoryOffer == nil,
                  subscription.subscriptionPeriod.unit == term.interval.unit, subscription.subscriptionPeriod.value == 1,
                  product.price == price, product.priceFormatStyle.currencyCode == "EUR"
            else { return nil }
            offers.append(VerifiedOffer(displayed: DisplayedOffer(interval: term.interval, priceMicros: term.priceMicros),
                                        product: product))
        }
        let identity = Permit.CatalogIdentity(storefrontID: storefront.id, group: terms.group,
            items: terms.offers.map { .init(interval: $0.interval.rawValue, product: $0.product, priceMicros: $0.priceMicros) })
        return Catalog(identity: identity, offers: offers)
    }

    private nonisolated static func now() -> UInt64 {
        clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW)
    }

    private func enroll(_ attest: DCAppAttestService, files: ProtectedAppleCheckoutFiles, bearer: String, owner: String,
                        isCurrent: @MainActor () -> Bool) async throws -> Key {
        typealias Permit = PublicAppleLaunchPermit
        try Task.checkCancellation()
        guard isCurrent() else { throw Permit.Failure.unavailable }
        let context: Installation = try await decoded(.context, Empty(), bearer: bearer, owner: owner)
        guard Permit.decodeDigest(context.slot) != nil, isCurrent() else { throw Permit.Failure.unavailable }
        if context.registered {
            guard let saved = try files.readKey(context.slot) else { throw Permit.Failure.unavailable }
            return try checkedKey(saved)
        }

        let challenge: EnrollmentChallenge = try await decoded(.challenge, Empty(), bearer: bearer, owner: owner)
        guard challenge.slot == context.slot, let nonce = Permit.decodeDigest(challenge.challenge),
              isCurrent() else { throw Permit.Failure.unavailable }
        let key = try checkedKey(try await attest.generateKey())
        try Task.checkCancellation()
        guard isCurrent() else { throw Permit.Failure.unavailable }
        // Keep the key if the enrollment reply is lost. A later successful
        // context response finds it under the same opaque installation slot.
        try files.saveKey(key.nativeID, slot: context.slot)
        let attestation = try await attest.attestKey(key.nativeID, clientDataHash: Data(SHA256.hash(data: nonce)))
        try Task.checkCancellation()
        guard isCurrent(), (1...(64 << 10)).contains(attestation.count) else { throw Permit.Failure.unavailable }
        _ = try await post(.enroll, Enrollment(challenge: challenge.challenge, keyId: key.wireID, proof: Permit.encode(attestation)),
                           bearer: bearer, owner: owner, status: 204)
        return key
    }

    private func checkedKey(_ value: String) throws -> Key {
        guard value.utf8.count == 44, let bytes = Data(base64Encoded: value), bytes.count == 32,
              value == bytes.base64EncodedString(), bytes.contains(where: { $0 != 0 })
        else { throw PublicAppleLaunchPermit.Failure.unavailable }
        return Key(nativeID: value, wireID: PublicAppleLaunchPermit.encode(bytes))
    }

    private func decoded<Response: Decodable>(_ route: Route, _ body: some Encodable, bearer: String, owner: String) async throws -> Response {
        let bytes = try await post(route, body, bearer: bearer, owner: owner, status: 200)
        return try JSONDecoder().decode(Response.self, from: bytes)
    }

    private func post(_ route: Route, _ body: some Encodable, bearer: String, owner: String, status: Int) async throws -> Data {
        try await send(route, input: JSONEncoder().encode(body), bearer: bearer, owner: owner, status: status)
    }

    private func send(_ route: Route, input: Data?, bearer: String, owner: String, status: Int) async throws -> Data {
        guard let url = URL(string: "https://mychef.dev/api/native/app/v1/billing/apple/" + route.rawValue),
              (route == .offers) == (input == nil)
        else { throw PublicAppleLaunchPermit.Failure.unavailable }
        let maxInput: Int
        switch route {
        case .enroll: maxInput = 90 << 10
        case .launch, .refusal: maxInput = 4096
        default: maxInput = 1024
        }
        guard (input?.count ?? 0) <= maxInput else { throw PublicAppleLaunchPermit.Failure.unavailable }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: route == .launch ? 5 : 15)
        request.httpMethod = input == nil ? "GET" : "POST"
        request.httpShouldHandleCookies = false
        request.httpBody = input
        request.setValue("Bearer " + bearer, forHTTPHeaderField: "Authorization")
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        if input != nil { request.setValue("application/json", forHTTPHeaderField: "Content-Type") }
        request.setValue("no-store", forHTTPHeaderField: "Cache-Control")
        let (bytes, result) = try await http.bytes(for: request)
        guard let response = result as? HTTPURLResponse, response.url == url
        else { throw PublicAppleLaunchPermit.Failure.unavailable }
        guard response.statusCode == status else { throw Rejected(status: response.statusCode) }
        guard response.value(forHTTPHeaderField: "X-MyChef-User") == owner,
              response.expectedContentLength <= 4096, status == 204 || response.mimeType == "application/json"
        else { throw PublicAppleLaunchPermit.Failure.unavailable }
        var data = Data()
        for try await byte in bytes {
            guard status != 204, data.count < 4096 else { throw PublicAppleLaunchPermit.Failure.unavailable }
            data.append(byte)
        }
        return data
    }
}

// Both the enrollment identity and the attempt markers stay on this device.
// Atomic writes complete before the request or the StoreKit call may proceed.
private struct ProtectedAppleCheckoutFiles {
    private let directory: URL

    init() throws {
        let manager = FileManager.default
        let support = try manager.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                      appropriateFor: nil, create: true)
        var root = support.appendingPathComponent("MyChefPublicAppleCheckout", isDirectory: true)
        try manager.createDirectory(at: root, withIntermediateDirectories: true,
                                    attributes: [.protectionKey: FileProtectionType.complete])
        var resources = URLResourceValues()
        resources.isExcludedFromBackup = true
        try root.setResourceValues(resources)
        try Self.syncDirectory(support.deletingLastPathComponent())
        try Self.syncDirectory(support)
        directory = root
    }

    func readKey(_ slot: String) throws -> String? {
        let data = try read(directory.appendingPathComponent("key-" + slot), limit: 44)
        return data.flatMap { String(data: $0, encoding: .utf8) }
    }

    func saveKey(_ key: String, slot: String) throws {
        try durableWrite(Data(key.utf8), to: directory.appendingPathComponent("key-" + slot))
    }

    var journal: PublicAppleLaunchPermit.Journal {
        PublicAppleLaunchPermit.Journal(read: { attempt in
            guard let data = try read(markerURL(attempt), limit: 512) else { return nil }
            let marker = try JSONDecoder().decode(PublicAppleLaunchPermit.Marker.self, from: data)
            guard marker.attempt == attempt else { throw PublicAppleLaunchPermit.Failure.unavailable }
            return marker
        }, save: { marker in
            let data = try JSONEncoder().encode(marker)
            try durableWrite(data, to: markerURL(marker.attempt))
        })
    }

    private func durableWrite(_ data: Data, to target: URL) throws {
        try data.write(to: target, options: [.atomic, .completeFileProtection])
        let handle = try FileHandle(forWritingTo: target)
        defer { try? handle.close() }
        // The atomic rename also changes directory metadata. Flush the entry
        // before requesting a full device write barrier for the record.
        try Self.syncDirectory(directory)
        while fcntl(handle.fileDescriptor, F_FULLFSYNC, 0) != 0 {
            guard errno == EINTR else { throw PublicAppleLaunchPermit.Failure.unavailable }
        }
    }

    private static func syncDirectory(_ directory: URL) throws {
        let fd = open(directory.path, O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW)
        guard fd >= 0 else { throw PublicAppleLaunchPermit.Failure.unavailable }
        defer { _ = close(fd) }
        while fsync(fd) != 0 {
            guard errno == EINTR else { throw PublicAppleLaunchPermit.Failure.unavailable }
        }
    }

    private func markerURL(_ attempt: UUID) -> URL {
        directory.appendingPathComponent("attempt-" + attempt.uuidString.lowercased())
    }

    private func read(_ url: URL, limit: Int) throws -> Data? {
        do {
            let handle = try FileHandle(forReadingFrom: url)
            defer { try? handle.close() }
            guard let data = try handle.read(upToCount: limit + 1), !data.isEmpty, data.count <= limit
            else { throw PublicAppleLaunchPermit.Failure.unavailable }
            return data
        } catch let error as CocoaError where error.code == .fileReadNoSuchFile || error.code == .fileNoSuchFile {
            return nil
        } catch let error as POSIXError where error.code == .ENOENT {
            return nil
        }
    }
}
