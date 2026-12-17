import Foundation
import StoreKit

@MainActor
enum PublicAppleSubscriberRecovery {
    enum Failure: Error {
        case unavailable
    }

    private struct RestoreRequest: Encodable {
        let email: String
        let password: String
        let reference: String
        let store = "apple"
    }

    private struct RestoreConfirmation: Decodable {
        struct Subscription: Decodable {
            let store: String
            let interval: String
            let paidThrough: String
        }

        let completeStoreTransaction: Bool
        let subscription: Subscription?

        var hasActiveAppleSubscription: Bool {
            guard let subscription, subscription.store == "apple", !subscription.paidThrough.isEmpty else { return false }
            return subscription.interval == "monthly" || subscription.interval == "annual"
        }
    }

    private static let http: URLSession = {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.httpCookieStorage = nil
        configuration.httpShouldSetCookies = false
        configuration.urlCredentialStorage = nil
        configuration.urlCache = nil
        configuration.requestCachePolicy = .reloadIgnoringLocalCacheData
        configuration.timeoutIntervalForRequest = 30
        configuration.timeoutIntervalForResource = 35
        return URLSession(configuration: configuration, delegate: NativeNoRedirectHTTPDelegate(), delegateQueue: nil)
    }()

    private static func isProduction(_ transaction: Transaction) -> Bool {
        if #available(iOS 16.0, *) {
            return transaction.environment == .production
        }
        return transaction.environmentStringRepresentation == "Production"
    }

    static func restore(email: String, password: String) async throws -> Bool {
        guard !email.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty,
              email.utf8.count <= 1024, !password.isEmpty, password.utf8.count <= 1024
        else { throw Failure.unavailable }

        // This is reached by the user's explicit restore button only.
        try await AppStore.sync()
        var scanned = 0
        var submitted = Set<UInt64>()
        for (unfinished, history) in [(true, Transaction.unfinished), (false, Transaction.currentEntitlements)] {
            for await entry in history {
                try Task.checkCancellation()
                scanned += 1
                guard scanned <= 128 else { throw Failure.unavailable }
                guard case .verified(let transaction) = entry, isProduction(transaction),
                      transaction.productType == .autoRenewable, transaction.appAccountToken != nil,
                      transaction.revocationDate == nil, submitted.insert(transaction.id).inserted
                else { continue }
                guard submitted.count <= 10 else { throw Failure.unavailable }
                guard let confirmation = try await restoreWithMyChef(email: email, password: password, transactionID: transaction.id)
                else { continue }
                if unfinished { await transaction.finish() }
                if confirmation.hasActiveAppleSubscription { return true }
            }
        }
        return false
    }

    private static func restoreWithMyChef(email: String, password: String, transactionID: UInt64) async throws -> RestoreConfirmation? {
        guard let target = URL(string: "https://mychef.dev/api/native/app/v1/subscription/restore")
        else { throw Failure.unavailable }
        let body = try JSONEncoder().encode(RestoreRequest(email: email, password: password, reference: String(transactionID)))
        guard body.count <= 4096 else { throw Failure.unavailable }
        var request = URLRequest(url: target)
        request.httpMethod = "POST"
        request.httpShouldHandleCookies = false
        request.httpBody = body
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        request.setValue("no-store", forHTTPHeaderField: "Cache-Control")

        let (bytes, result) = try await http.bytes(for: request)
        guard let response = result as? HTTPURLResponse, response.url == target else { throw Failure.unavailable }
        if response.statusCode == 404 { return nil }
        guard response.statusCode == 200, response.mimeType == "application/json",
              response.expectedContentLength <= 4096 else { throw Failure.unavailable }
        var details = Data()
        for try await byte in bytes {
            guard details.count < 4096 else { throw Failure.unavailable }
            details.append(byte)
        }
        let confirmation = try JSONDecoder().decode(RestoreConfirmation.self, from: details)
        guard confirmation.completeStoreTransaction else { throw Failure.unavailable }
        return confirmation
    }
}
