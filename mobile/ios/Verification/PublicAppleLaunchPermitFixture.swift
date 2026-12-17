import Foundation
import CryptoKit

@main
struct PublicAppleLaunchPermitFixture {
    typealias Permit = PublicAppleLaunchPermit
    enum FixtureFailure: Error { case storeOutcomeUnknown }

    @MainActor static func main() async throws {
        let attempt = UUID(uuidString: "96d37b57-55a4-4a46-959a-0392f4d848fd")!
        let binding = UUID(uuidString: "70fed1c9-22fa-4fbf-9477-28d43a03c64e")!
        let challenge = Data((1...32).map { UInt8($0) })
        let hash = try Permit.assertionHash(attempt: attempt, binding: binding, interval: "monthly", challenge: challenge)
        let hex = hash.map { String(format: "%02x", $0) }.joined()
        precondition(hex == "53b061cd30d99782efd04d1ce7a6e8622c00590aa365c87260dcf194f072fdb8")
        let permit = Permit.encode(challenge)
        let refusalChallenge = Permit.encode(Data((33...64).map { UInt8($0) }))
        let refusalHash = try Permit.refusalAssertionHash(attempt: attempt, binding: binding, interval: "monthly",
                                                         permit: permit, challenge: refusalChallenge)
        precondition(refusalHash.map { String(format: "%02x", $0) }.joined() ==
                     "e4936db9dc67f0f3762b7a589aac061cd47675821a51cdd6209a2c013be7249d")
        precondition(Permit.decodeDigest(permit) == challenge)
        precondition(Permit.decodeDigest(permit + "=") == nil)
        let validGrant = Permit.Grant(permit: permit, millis: 5000)
        let delayFromReceipt = try Permit.refusalDelay(received: 40, now: 41, millis: validGrant.millis)
        precondition(delayFromReceipt == 4_999_999_999)
        let delayAfterCutoff = try Permit.refusalDelay(received: 40, now: 5_000_000_040, millis: validGrant.millis)
        precondition(delayAfterCutoff == 0)
        let generation = UUID()
        let bearer = String(repeating: "a", count: 64)
        let product = Permit.CatalogIdentity.Item(interval: "monthly", product: "mychef.monthly", priceMicros: 6_990_000)
        let catalog = Permit.CatalogIdentity(storefrontID: "143446", group: "123", items: [product])
        let selection = Permit.Selection(owner: "41", accessDigest: Data(SHA256.hash(data: Data(bearer.utf8))),
                                         generation: generation, catalog: catalog)
        precondition(selection.matches(ticket: selection.ticket, owner: "41", bearer: bearer, generation: generation))
        precondition(!selection.matches(ticket: UUID(), owner: "41", bearer: bearer, generation: generation))
        precondition(!selection.matches(ticket: selection.ticket, owner: "42", bearer: bearer, generation: generation))
        precondition(!selection.matches(ticket: selection.ticket, owner: "41", bearer: "rotated", generation: generation))
        precondition(!selection.matches(ticket: selection.ticket, owner: "41", bearer: bearer, generation: UUID()))
        let substitution = Permit.CatalogIdentity.Item(interval: product.interval, product: "mychef.replacement",
                                                         priceMicros: product.priceMicros)
        precondition(selection.catalog != Permit.CatalogIdentity(storefrontID: catalog.storefrontID,
                                                                 group: catalog.group, items: [substitution]))
        precondition(selection.catalog != Permit.CatalogIdentity(storefrontID: catalog.storefrontID,
                                                                 group: "124", items: [product]))
        precondition(selection.catalog != Permit.CatalogIdentity(storefrontID: "143442", group: catalog.group, items: [product]))

        var marker: Permit.Marker?
        var instant: UInt64 = 10
        var foreground = true
        var calls = 0
        var simulateSlowWrite = false
        var simulateWriteFailure = false
        let now = { instant }
        let current = { foreground }
        let journal = Permit.Journal(read: { _ in marker }, save: {
            if $0.phase == .invocationRecorded {
                if simulateWriteFailure { throw Permit.Failure.unavailable }
                if simulateSlowWrite { instant += 5_000_000_000 }
            }
            marker = $0
        })
        let openStore: @MainActor () async throws -> Void = {
            precondition(marker?.phase == .invocationRecorded)
            calls += 1
        }

        let first = try Permit.Request(attempt: attempt, journal: journal, now: now)
        precondition(marker?.phase == .requested)
        instant += 4_999_999_999
        let firstResult = try await first.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore)
        precondition(firstResult == .invoked)
        await refuse { try await first.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore) }
        await refuse { _ = try Permit.Request(attempt: attempt, journal: journal, now: now) }
        precondition(calls == 1)

        marker = nil
        let lateResponse = try Permit.Request(attempt: attempt, journal: journal, now: now)
        await refuse { _ = try Permit.Request(attempt: attempt, journal: journal, now: now) }
        instant += 5_000_000_000
        let lateResult = try await lateResponse.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore)
        precondition(lateResult == .refusedBeforeInvocation)
        await refuse { try await lateResponse.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore) }
        precondition(marker?.phase == .requested)

        let inactive = try reset()
        foreground = false
        await refuse { try await inactive.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore) }
        precondition(marker?.phase == .requested)
        foreground = true

        let malformed = try reset()
        await refuse { try await malformed.invoke(grant: .init(permit: permit, millis: 5001), now: now, isCurrent: current, store: openStore) }
        precondition(marker?.phase == .requested)

        let delay = try reset()
        simulateSlowWrite = true
        let delayResult = try await delay.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore)
        precondition(delayResult == .refusedBeforeInvocation)
        precondition(marker?.phase == .invocationRecorded)
        simulateSlowWrite = false

        let failure = try reset()
        simulateWriteFailure = true
        await refuse { try await failure.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore) }
        precondition(marker?.phase == .requested)
        simulateWriteFailure = false

        let uncertain = try reset()
        do {
            _ = try await uncertain.invoke(grant: validGrant, now: now, isCurrent: current) {
                try await openStore()
                throw FixtureFailure.storeOutcomeUnknown
            }
            preconditionFailure("An unknown StoreKit outcome was accepted")
        } catch FixtureFailure.storeOutcomeUnknown {
            precondition(marker?.phase == .invocationRecorded)
        }
        await refuse { try await uncertain.invoke(grant: validGrant, now: now, isCurrent: current, store: openStore) }
        await refuse { _ = try Permit.Request(attempt: attempt, journal: journal, now: now) }
        precondition(calls == 2)
        print("StoreKit launch permit fixture passed")

        func reset() throws -> Permit.Request {
            marker = nil
            return try Permit.Request(attempt: attempt, journal: journal, now: now)
        }
    }

    @MainActor private static func refuse<T>(_ operation: () async throws -> T) async {
        do {
            _ = try await operation()
            preconditionFailure("An invalid launch was accepted")
        } catch Permit.Failure.unavailable {
            return
        } catch {
            preconditionFailure("Unexpected launch error: \(error)")
        }
    }
}
