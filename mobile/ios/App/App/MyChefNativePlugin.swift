import UserNotifications
import Foundation
import StoreKit
import CoreFoundation
import Security
import Capacitor
import CryptoKit
import UIKit
import WebKit

func nativeReply(_ call: CAPPluginCall?, _ data: [String: Any] = [:]) {
    guard let call = call else { return }
    var value = data; value["_callNonce"] = call.getString("_callNonce") ?? ""
    call.resolve(value)
}

private enum NativeFailure: Error { case invalid }

private struct ReviewerReply: Sendable {
    let status: Int
    let headers: [String: String]
    let body: Data
}

final class NativeNoRedirectHTTPDelegate: NSObject, URLSessionTaskDelegate, @unchecked Sendable {
    func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                    newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        completionHandler(challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust
                          ? .performDefaultHandling : .cancelAuthenticationChallenge, nil)
    }
}

private actor PublicReviewerClient {
    private let origin = "https://mychef.dev/api/native/app/v1/"
    private var generation = UUID()
    private struct Grant: Sendable {
        let token: String
        let deadline: TimeInterval
    }

    private var bearer: Grant?
    private var revokeOnly: Grant?
    private var revocationID: String?
    private var revokeExpired = false
    private var loginID: String?
    private var requests: [String: Task<ReviewerReply, Error>] = [:]
    private var cancelled: [String: TimeInterval] = [:]
    private let http: URLSession = {
        let config = URLSessionConfiguration.ephemeral
        config.httpCookieStorage = nil
        config.httpShouldSetCookies = false
        config.urlCredentialStorage = nil
        config.urlCache = nil
        config.timeoutIntervalForRequest = 15
        config.timeoutIntervalForResource = 20
        return URLSession(configuration: config, delegate: NativeNoRedirectHTTPDelegate(), delegateQueue: nil)
    }()

    func request(id: String, path: String, method: String, headerNames: [String], encoded: String?) async throws -> ReviewerReply {
        expireCancellations()
        guard requests[id] == nil, cancelled[id] == nil,
              Set(headerNames).isSubset(of: ["accept", "content-type"]),
              headerNames.count == Set(headerNames).count else { throw NativeFailure.invalid }
        let route = try Self.route(path, method, encoded)
        if let grant = revokeOnly, ProcessInfo.processInfo.systemUptime >= grant.deadline {
            revokeOnly = nil
            revokeExpired = true
        }
        let work: Task<ReviewerReply, Error>
        if route.path == "reviewer/logout" {
            guard revocationID == nil else { throw NativeFailure.invalid }
            if let grant = bearer {
                revokeExpired = ProcessInfo.processInfo.systemUptime >= grant.deadline
                revokeOnly = revokeExpired ? nil : grant
            }
            let grant = revokeOnly
            let expired = revokeExpired
            reset()
            revocationID = id
            work = Task { try await self.revoke(grant, expired: expired) }
        } else {
            guard requests.count < 16 else { throw NativeFailure.invalid }
            work = Task { try await self.execute(id: id, path: route.path, method: method, body: route.body) }
        }
        requests[id] = work
        defer {
            requests.removeValue(forKey: id)
            if revocationID == id { revocationID = nil }
        }
        return try await work.value
    }

    func cancel(_ id: String) {
        expireCancellations()
        if cancelled.count >= 64, let oldest = cancelled.min(by: { $0.value < $1.value })?.key {
            cancelled.removeValue(forKey: oldest)
        }
        cancelled[id] = ProcessInfo.processInfo.systemUptime + 20
        requests[id]?.cancel()
        if loginID == id { reset() }
    }

    func close() {
        reset()
        revokeOnly = nil
        for request in requests.values { request.cancel() }
        cancelled.removeAll()
        http.invalidateAndCancel()
    }

    private func expireCancellations() {
        let now = ProcessInfo.processInfo.systemUptime
        cancelled = cancelled.filter { $0.value > now }
    }

    private func reset() {
        generation = UUID()
        loginID = nil
        bearer = nil
    }

    private static func route(_ path: String, _ method: String, _ encoded: String?) throws -> (path: String, body: Data?) {
        let prefix = "/api/native/v1/"
        guard path.hasPrefix(prefix) else { throw NativeFailure.invalid }
        let suffix = String(path.dropFirst(prefix.count))
        if suffix == "reviewer/login" && method == "POST" {
            return (suffix, try decode(encoded, limit: 4096))
        }
        if (suffix == "reviewer/profile" && method == "GET") || (suffix == "reviewer/logout" && method == "POST") {
            guard encoded == nil else { throw NativeFailure.invalid }
            return (suffix, nil)
        }
        if suffix.range(of: #"^shopping/[0-9]{4}-[0-9]{2}-[0-9]{2}$"#, options: .regularExpression) != nil {
            if method == "PUT" { return (suffix, try decode(encoded, limit: 65536)) }
            if method == "GET" && encoded == nil { return (suffix, nil) }
        }
        if suffix.hasPrefix("menus?"), method == "GET", encoded == nil, suffix.count <= 134,
           suffix.range(of: #"^menus\?[a-z0-9=&-]+$"#, options: .regularExpression) != nil,
           let items = URLComponents(string: suffix)?.queryItems,
           Set(items.map(\.name)).count == items.count,
           items.allSatisfy({ ["from", "to", "limit", "offset"].contains($0.name) }) {
            return (suffix, nil)
        }
        throw NativeFailure.invalid
    }

    private static func decode(_ encoded: String?, limit: Int) throws -> Data {
        guard let encoded, encoded.utf8.count <= ((limit + 2) / 3) * 4,
              let data = Data(base64Encoded: encoded), !data.isEmpty, data.count <= limit else { throw NativeFailure.invalid }
        return data
    }

    private func execute(id: String, path: String, method: String, body: Data?) async throws -> ReviewerReply {
        try Task.checkCancellation()
        if path == "reviewer/login" {
            guard revokeOnly == nil, bearer == nil else { throw NativeFailure.invalid }
            revokeExpired = false
            reset()
            loginID = id
            let current = generation
            let challenge = try await fetch("reviewer/challenge", "POST", limit: 4096)
            try check(current)
            guard challenge.status == 200 else { return publicFailure(challenge) }
            guard let proof = try field("proof", in: challenge.body, matching: #"^[A-Za-z0-9_-]{43}$"#) else { throw NativeFailure.invalid }
            let login = try await fetch(path, method, body: body, proof: proof, limit: 4096)
            try check(current)
            guard login.status == 200 else { return publicFailure(login) }
            guard let token = try field("token", in: login.body, matching: #"^[a-f0-9]{64}$"#) else { throw NativeFailure.invalid }
            // Use the server's maximum grant lifetime, measured conservatively from receipt.
            bearer = Grant(token: token, deadline: ProcessInfo.processInfo.systemUptime + 30 * 60)
            return ReviewerReply(status: 204, headers: [:], body: Data())
        }
        guard let grant = bearer else { return ReviewerReply(status: 401, headers: [:], body: Data()) }
        let current = generation
        let reply = try await fetch(path, method, body: body, token: grant.token, limit: 2 * 1024 * 1024)
        try check(current)
        if reply.status == 401 || reply.status == 403 { reset() }
        return reply
    }

    private func revoke(_ grant: Grant?, expired: Bool) async throws -> ReviewerReply {
        try Task.checkCancellation()
        guard let grant else {
            return ReviewerReply(status: expired ? 410 : 204, headers: [:], body: Data())
        }
        let answer: ReviewerReply
        do {
            answer = try await fetch("reviewer/logout", "POST", token: grant.token, limit: 4096)
        } catch {
            return ReviewerReply(status: 503, headers: [:], body: Data())
        }
        guard answer.status == 204 else { return ReviewerReply(status: 503, headers: [:], body: Data()) }
        if revokeOnly?.token == grant.token { revokeOnly = nil }
        return ReviewerReply(status: 204, headers: [:], body: Data())
    }

    private func check(_ current: UUID) throws {
        try Task.checkCancellation()
        guard current == generation else { throw NativeFailure.invalid }
    }

    private func publicFailure(_ reply: ReviewerReply) -> ReviewerReply {
        return ReviewerReply(status: reply.status >= 400 ? reply.status : 502, headers: [:], body: Data())
    }

    func ordinaryShoppingAccount(_ accessToken: String) async throws -> (String, String) {
        let response = try await fetch("profile", "GET", token: accessToken, limit: 32768)
        guard response.status == 200,
              let owner = try field("id", in: response.body, matching: "^[0-9]{1,20}$"),
              let instance = try field("accountInstance", in: response.body, matching: "^[a-f0-9]{32}$"),
              response.headers["X-MyChef-User"] == owner else { throw NativeFailure.invalid }
        return (owner, instance)
    }

    private func field(_ name: String, in data: Data, matching regex: String) throws -> String? {
        guard let value = try JSONSerialization.jsonObject(with: data) as? [String: Any],
              let text = value[name] as? String,
              text.range(of: regex, options: .regularExpression) != nil else { return nil }
        return text
    }

    private func fetch(_ path: String, _ method: String, body: Data? = nil, token: String? = nil,
                       proof: String? = nil, limit: Int) async throws -> ReviewerReply {
        guard let url = URL(string: origin + path) else { throw NativeFailure.invalid }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 15)
        request.httpMethod = method
        request.httpShouldHandleCookies = false
        request.setValue("application/json", forHTTPHeaderField: "Accept")
        request.setValue("no-store", forHTTPHeaderField: "Cache-Control")
        if let body {
            request.httpBody = body
            request.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        if let token { request.setValue("Bearer " + token, forHTTPHeaderField: "Authorization") }
        if let proof { request.setValue(proof, forHTTPHeaderField: "X-MyChef-Reviewer-Proof") }
        let (bytes, result) = try await http.bytes(for: request)
        guard let response = result as? HTTPURLResponse, response.url == url,
              (200...599).contains(response.statusCode), !(300...399).contains(response.statusCode),
              response.expectedContentLength <= Int64(limit) else { throw NativeFailure.invalid }
        var data = Data()
        for try await byte in bytes {
            guard data.count < limit else { throw NativeFailure.invalid }
            data.append(byte)
        }
        var headers: [String: String] = [:]
        for name in ["Content-Type", "X-MyChef-User", "Retry-After"] {
            headers[name] = response.value(forHTTPHeaderField: name)
        }
        return ReviewerReply(status: response.statusCode, headers: headers, body: data)
    }
}

// This-device-only Keychain items are unavailable while the device is locked.
// The app-container marker also prevents a reinstall reviving a retained item.
final class ProtectedRefresh {
    private let service: String
    private var query: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: service,
         kSecAttrAccount as String: "installation",
         kSecAttrSynchronizable as String: false]
    }
    init(publicLane: Bool = false) throws {
        service = publicLane ? "dev.mychef.app.public.refresh.v1" : "com.gkldevelopment.mychef.preview.refresh.v1"
        let manager = FileManager.default
        let name = publicLane ? "MyChefPublicNative" : "MyChefNative"
        var directory = try manager.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                        appropriateFor: nil, create: true).appendingPathComponent(name, isDirectory: true)
        try manager.createDirectory(at: directory, withIntermediateDirectories: true,
                                    attributes: [.protectionKey: FileProtectionType.complete])
        var resources = URLResourceValues(); resources.isExcludedFromBackup = true
        try directory.setResourceValues(resources)
        let marker = directory.appendingPathComponent("installation.v1")
        if !manager.fileExists(atPath: marker.path) {
            let status = SecItemDelete(query as CFDictionary)
            guard status == errSecSuccess || status == errSecItemNotFound else { throw NativeFailure.invalid }
            try Data([1]).write(to: marker, options: [.atomic, .completeFileProtection])
        }
    }
    func read() throws -> String? {
        var input = query; input[kSecReturnData as String] = true; input[kSecMatchLimit as String] = kSecMatchLimitOne
        var output: CFTypeRef?
        let status = SecItemCopyMatching(input as CFDictionary, &output)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let data = output as? Data,
              let value = String(data: data, encoding: .utf8),
              value.range(of: "^[a-f0-9]{64}$", options: .regularExpression) != nil else { throw NativeFailure.invalid }
        return value
    }
    func write(_ value: String?) throws {
        guard let value = value else {
            let status = SecItemDelete(query as CFDictionary)
            guard status == errSecSuccess || status == errSecItemNotFound else { throw NativeFailure.invalid }
            return
        }
        guard value.range(of: "^[a-f0-9]{64}$", options: .regularExpression) != nil else { throw NativeFailure.invalid }
        let attributes: [String: Any] = [kSecValueData as String: Data(value.utf8),
                                       kSecAttrAccessible as String: kSecAttrAccessibleWhenUnlockedThisDeviceOnly]
        let status = SecItemUpdate(query as CFDictionary, attributes as CFDictionary)
        if status == errSecItemNotFound {
            var input = query; attributes.forEach { input[$0.key] = $0.value }
            guard SecItemAdd(input as CFDictionary, nil) == errSecSuccess else { throw NativeFailure.invalid }
        } else if status != errSecSuccess { throw NativeFailure.invalid }
    }
}

private final class NativeRequestState {
    let call: CAPPluginCall
    let requestId: String
    let task: URLSessionDataTask
    var response: HTTPURLResponse?
    var bytes = Data()
    let image: Bool
    init(_ call: CAPPluginCall, _ requestId: String, _ task: URLSessionDataTask, image: Bool = false) {
        self.call = call; self.requestId = requestId; self.task = task
        self.image = image
    }
}

@objc(MyChefNativePlugin)
public class MyChefNativePlugin: CAPPlugin, CAPBridgedPlugin, URLSessionDataDelegate {
    public let identifier = "MyChefNativePlugin"
    public let jsName = "MyChefNative"
    public let pluginMethods: [CAPPluginMethod] = [
        CAPPluginMethod(name: "readRuntime", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "reminderPermission", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "reminderRegistration", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "stopReminderRegistration", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "openReminderSettings", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "configuration", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "readRefresh", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "writeRefresh", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "readPublicRefresh", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "writePublicRefresh", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "readShopping", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "writeShopping", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "clearShopping", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "readPublicShopping", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "writePublicShopping", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "clearPublicShopping", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "pilotShoppingUpdate", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "pickPhotos", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "saveExport", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "openExternal", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "restorePublicSubscription", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "readPublicAppleOffers", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "purchasePublicAppleSubscription", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "invalidatePublicAppleCheckout", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "publicImage", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "cancelMedia", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "request", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "cancelRequest", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "billingPrepare", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "billingQuotes", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "billingPurchase", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "billingUnfinished", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "billingRestore", returnType: CAPPluginReturnPromise),
        CAPPluginMethod(name: "billingFinish", returnType: CAPPluginReturnPromise)
    ]
    private let storageQueue = DispatchQueue(label: "com.gkldevelopment.mychef.native-storage")
    private var refresh: ProtectedRefresh?
    private var shopping: ProtectedShopping?
    private var media: NativeMedia?
    private var runtimeObserver: NSObjectProtocol?
    private var appleCheckoutObserver: NSObjectProtocol?
    private var appleCheckoutGeneration = UUID()
    @MainActor private var appleCheckout: PublicAppleCheckout?
    private var origin: String?
    private var identityLane: String { getConfig().getString("identityLane") ?? "preview" }

    private func keepPrivateStorageClosed(_ call: CAPPluginCall) -> Bool {
        guard NativeAppIdentity.isPublic(identityLane) else { return false }
        call.reject("Public account storage is unavailable", "native_storage")
        return true
    }
    private var purchaseObserver: Task<Void, Never>?
    private var purchaseUpdated = false

    private var isPreviewBilling: Bool {
        identityLane == "preview" && Bundle.main.bundleIdentifier == "com.gkldevelopment.mychef.preview"
    }

    private func previewBillingAllowed(_ call: CAPPluginCall) -> Bool {
        if isPreviewBilling && origin != nil { return true }
        call.reject("Subscription is unavailable", "native_billing")
        return false
    }

    #if targetEnvironment(simulator) && MYCHEF_BILLING_SIMULATOR
    fileprivate var billingFixtureOrigin: Bool { isPreviewBilling && origin == "https://localhost:8977" }
    #endif
    private let lock = NSLock()
    private var pending: [Int: NativeRequestState] = [:]
    private var shoppingRequests = Set<String>()
    private var appleReminderRequest: (id: String, task: Task<Void, Never>?)?
    private let maximumResponse = 32 * 1024 * 1024
    private let safeRequestHeaders: Set<String> = ["accept", "content-type", "authorization", "idempotency-key", "x-mychef-analytics-revision", "if-match", "if-none-match"]
    private let safeResponseHeaders: Set<String> = ["content-type", "content-disposition", "date", "etag", "x-mychef-user", "retry-after"]
    private var http: URLSession?
    private let reviewer = PublicReviewerClient()
    @MainActor private var publicSubscriptionRestorePending = false
    private func configureHTTP() {
        let config = URLSessionConfiguration.ephemeral
        config.httpCookieStorage = nil; config.httpShouldSetCookies = false; config.urlCache = nil
        config.urlCredentialStorage = nil; config.requestCachePolicy = .reloadIgnoringLocalCacheData
        config.timeoutIntervalForRequest = 60; config.timeoutIntervalForResource = 90
        let queue = OperationQueue(); queue.maxConcurrentOperationCount = 1
        http = URLSession(configuration: config, delegate: self, delegateQueue: queue)
    }
    public override func load() {
        runtimeObserver = NotificationCenter.default.addObserver(forName: NativeRuntime.changed, object: nil, queue: .main) { [weak self] _ in
            self?.notifyListeners("runtime", data: [:])
        }
        origin = NativeAppIdentity.apiOrigin(bundle: Bundle.main.bundleIdentifier,
                                             lane: identityLane,
                                             value: getConfig().getString("apiOrigin") ?? "")
        if origin != nil { configureHTTP() }
        if NativeAppIdentity.isPublic(identityLane) {
            appleCheckoutObserver = NotificationCenter.default.addObserver(
                forName: UIApplication.willResignActiveNotification, object: nil, queue: nil
            ) { [weak self] _ in self?.retireAppleCheckout() }
        }
    }
    @objc func readRuntime(_ call: CAPPluginCall) {
        DispatchQueue.main.async { [self] in
            guard let origin = origin else { call.reject("App state is unavailable", "native_runtime"); return }
            var snapshot = NativeRuntime.shared.snapshot(origin: origin, lane: getConfig().getString("identityLane") ?? "preview")
            if isPreviewBilling && purchaseUpdated {
                snapshot["billingChanged"] = true
                purchaseUpdated = false
            }
            let traits = bridge?.webView?.traitCollection
            let scaled = UIFontMetrics(forTextStyle: .body).scaledValue(for: 16, compatibleWith: traits)
            snapshot["textScale"] = Double(scaled / 16)
            nativeReply(call, snapshot)
        }
    }
    private var reminderPermissionGeneration = 0
    private var explicitAppleReminderConsent = false

    #if targetEnvironment(simulator)
    fileprivate var isReminderFixture: Bool { origin == "https://localhost:8977" }
    #endif

    @objc func reminderPermission(_ call: CAPPluginCall) {
        DispatchQueue.main.async { [self] in
            reminderPermissionGeneration += 1
            let generation = reminderPermissionGeneration
            let center = UNUserNotificationCenter.current()
            func finish(_ allowed: Bool) {
                DispatchQueue.main.async { [self] in
                    let active = generation == reminderPermissionGeneration && allowed
                    if active {
                        if call.getBool("prompt") == true { explicitAppleReminderConsent = true }
                        #if targetEnvironment(simulator)
                        if origin == "https://localhost:8977" { NativeRuntime.shared.startFixtureReminderRegistration() }
                        #else
                        NativeRuntime.shared.startReminderRegistration()
                        #endif
                    }
                    nativeReply(call, ["allowed": active])
                }
            }
            center.getNotificationSettings { [self] settings in
                if settings.authorizationStatus == .notDetermined && call.getBool("prompt") == true {
                    center.requestAuthorization(options: [.alert, .sound]) { allowed, _ in finish(allowed) }
                } else {
                    finish(NativeRuntime.reminderPermissionAllows(settings.authorizationStatus))
                }
            }
        }
    }

    @objc func reminderRegistration(_ call: CAPPluginCall) {
        UNUserNotificationCenter.current().getNotificationSettings { [self] settings in
            DispatchQueue.main.async { [self] in
                let allowed = NativeRuntime.reminderPermissionAllows(settings.authorizationStatus)
                if !allowed {
                    explicitAppleReminderConsent = false
                    cancelAppleReminderWork()
                    NativeRuntime.shared.stopReminderRegistration()
                }
                if AppleReminderLane(rawValue: identityLane) != nil {
                    let generation = allowed ? NativeRuntime.shared.appleReminderProofGeneration() : nil
                    nativeReply(call, ["allowed": allowed, "token": NSNull(),
                                       "nativeGeneration": generation.map { $0.uuidString } as Any? ?? NSNull()])
                } else {
                    let token = allowed ? NativeRuntime.shared.currentReminderToken() : nil
                    nativeReply(call, ["allowed": allowed, "token": token as Any? ?? NSNull()])
                }
            }
        }
    }

    @objc func stopReminderRegistration(_ call: CAPPluginCall) {
        DispatchQueue.main.async { [self] in
            reminderPermissionGeneration += 1
            explicitAppleReminderConsent = false
            cancelAppleReminderWork()
            NativeRuntime.shared.stopReminderRegistration()
            nativeReply(call)
        }
    }

    @objc func openReminderSettings(_ call: CAPPluginCall) {
        DispatchQueue.main.async {
            let target: String
            if #available(iOS 16.0, *) { target = UIApplication.openNotificationSettingsURLString }
            else { target = UIApplication.openSettingsURLString }
            if let url = URL(string: target) {
                UIApplication.shared.open(url)
            }
            nativeReply(call)
        }
    }

    @objc func configuration(_ call: CAPPluginCall) {
        guard let origin = origin else { call.reject("Private API configuration is unavailable", "native_configuration"); return }
        nativeReply(call, ["platform": "ios", "apiOrigin": origin, "identityLane": getConfig().getString("identityLane") ?? "preview"])
    }
    @objc func readRefresh(_ call: CAPPluginCall) {
        if !keepPrivateStorageClosed(call) { readRefreshValue(call, publicLane: false) }
    }
    @objc func writeRefresh(_ call: CAPPluginCall) {
        if !keepPrivateStorageClosed(call) { writeRefreshValue(call, publicLane: false) }
    }
    @objc func readPublicRefresh(_ call: CAPPluginCall) {
        guard NativeAppIdentity.isPublic(identityLane) else { call.reject("Protected device storage is unavailable", "native_storage"); return }
        readRefreshValue(call, publicLane: true)
    }
    @objc func writePublicRefresh(_ call: CAPPluginCall) {
        guard NativeAppIdentity.isPublic(identityLane) else { call.reject("Protected device storage is unavailable", "native_storage"); return }
        if call.options["value"] is NSNull, call.options["expected"] == nil {
            retireAppleCheckout()
        }
        writeRefreshValue(call, publicLane: true)
    }
    private func readRefreshValue(_ call: CAPPluginCall, publicLane: Bool) {
        storageQueue.async { [self] in
            do {
                if refresh == nil { refresh = try ProtectedRefresh(publicLane: publicLane) }
                let value = try refresh!.read()
                nativeReply(call, ["value": value as Any? ?? NSNull()])
            } catch { call.reject("Protected device storage is unavailable", "native_storage") }
        }
    }
    private func writeRefreshValue(_ call: CAPPluginCall, publicLane: Bool) {
        storageQueue.async { [self] in
            do {
                guard let input = call.options["value"], input is String || input is NSNull else { throw NativeFailure.invalid }
                if refresh == nil { refresh = try ProtectedRefresh(publicLane: publicLane) }
                if let conditional = call.options["expected"] {
                    guard publicLane, input is NSNull, let expected = conditional as? String,
                          expected.range(of: #"\A[a-f0-9]{64}\z"#, options: .regularExpression) != nil
                    else { throw NativeFailure.invalid }
                    if try refresh!.read() == expected {
                        retireAppleCheckout()
                        try refresh!.write(nil)
                    }
                } else {
                    try refresh!.write(input as? String)
                }
                nativeReply(call)
            } catch { call.reject("Protected device storage is unavailable", "native_storage") }
        }
    }
    @objc func request(_ call: CAPPluginCall) {
        do {
            guard let origin = origin, let http = http, let path = call.getString("path"),
                  path.hasPrefix("/api/native/v1/"), !path.contains("\\"), !path.contains("#"),
                  !path.contains("\r"), !path.contains("\n"),
                  !path.split(separator: "?", maxSplits: 1)[0].contains("%"),
                  !path.split(separator: "?", maxSplits: 1)[0].split(separator: "/").contains(where: { $0 == "." || $0 == ".." }),
                  let requestId = call.getString("requestId"), UUID(uuidString: requestId) != nil,
                  let method = call.getString("method"), ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE"].contains(method)
            else { throw NativeFailure.invalid }
            let headers = call.getObject("headers") ?? [:]
            if let lane = AppleReminderLane(rawValue: identityLane) {
                if method == "PUT", AppleReminderLane.registrationPath(path, lane: identityLane) {
                    let authorization = headers.filter { $0.key.lowercased() == "authorization" }
                    guard call.options["body"] == nil, authorization.count == 1,
                          let value = authorization.first?.value as? String,
                          value.range(of: #"\ABearer [a-f0-9]{64}\z"#, options: .regularExpression) != nil
                    else { throw NativeFailure.invalid }
                    startAppleReminderWork(call, id: requestId, origin: origin, lane: lane, bearer: String(value.dropFirst(7)))
                    return
                }
                let prefix = lane == .publicApp ? NativeAppIdentity.ordinaryPrefix : "/api/native/v1/"
                if (method == "POST" && ["login", "refresh", "logout", "account/deletion"].contains(where: { path == prefix + $0 })) ||
                    (method == "DELETE" && AppleReminderLane.registrationPath(path, lane: identityLane)) {
                    cancelAppleReminderWork()
                }
            }
            let ordinary = path.hasPrefix(NativeAppIdentity.ordinaryPrefix)
            if ordinary, method == "POST", ["login", "refresh", "logout", "account/deletion", "account/password", "email/verification/confirm"]
                .contains(where: { path == NativeAppIdentity.ordinaryPrefix + $0 }) {
                retireAppleCheckout()
            }
            let subscriber = path.hasPrefix(NativeAppIdentity.subscriberPrefix)
            let routed: String?
            if subscriber {
                routed = NativeAppIdentity.publicSubscriberStatusPath(lane: identityLane, method: method, logicalPath: path)
            } else if ordinary {
                routed = NativeAppIdentity.publicOrdinaryPath(lane: identityLane, method: method, logicalPath: path)
            } else {
                routed = NativeAppIdentity.apiPath(lane: identityLane, logicalPath: path)
            }
            guard let routed, let target = URL(string: origin + routed) else { throw NativeFailure.invalid }
            let encodedBody = call.getString("body")
            if subscriber {
                guard headers.count == 2, headers["accept"] as? String == "application/json",
                      headers["content-type"] as? String == "application/json", let encodedBody,
                      !encodedBody.isEmpty, encodedBody.utf8.count <= 5464
                else { throw NativeFailure.invalid }
            }
            if !ordinary && !subscriber && !NativeAppIdentity.allowsPublicProbe(lane: identityLane, method: method, path: path,
                                                   headerNames: headers.keys.map { $0.lowercased() }, body: encodedBody) {
                let headerNames = headers.keys.map { $0.lowercased() }
                Task { [reviewer] in
                    do {
                        let reply = try await reviewer.request(id: requestId, path: path, method: method,
                                                               headerNames: headerNames, encoded: encodedBody)
                        nativeReply(call, ["status": reply.status, "headers": reply.headers, "body": reply.body.base64EncodedString()])
                    } catch { call.reject("Reviewer access is unavailable", "native_request") }
                }
                return
            }
            var request = URLRequest(url: target, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 60)
            request.httpMethod = method; request.httpShouldHandleCookies = false
            request.setValue("no-store", forHTTPHeaderField: "Cache-Control")
            for (key, raw) in headers {
                let name = key.lowercased()
                if !safeRequestHeaders.contains(name) { continue }
                guard let value = raw as? String, value.utf8.count <= 8192, !value.contains("\r"), !value.contains("\n"),
                      name != "authorization" || value.range(of: "^Bearer [a-f0-9]{64}$", options: .regularExpression) != nil
                else { throw NativeFailure.invalid }
                request.setValue(value, forHTTPHeaderField: name)
            }
            if let encoded = encodedBody {
                guard encoded.count <= 32 * 1024 * 1024,
                      let bytes = Data(base64Encoded: encoded), bytes.count <= (subscriber ? 4096 : 24 * 1024 * 1024),
                      method != "GET", method != "HEAD" else { throw NativeFailure.invalid }
                request.httpBody = bytes
            }
            lock.lock()
            guard pending.count < 32, !pending.values.contains(where: { $0.requestId == requestId }) else { lock.unlock(); throw NativeFailure.invalid }
            let task = http.dataTask(with: request)
            pending[task.taskIdentifier] = NativeRequestState(call, requestId, task)
            lock.unlock(); task.resume()
        } catch { call.reject("The private API request failed", "native_request") }
    }
    private func startAppleReminderWork(_ call: CAPPluginCall, id: String, origin: String,
                                        lane: AppleReminderLane, bearer: String) {
        lock.lock()
        guard appleReminderRequest == nil else {
            lock.unlock()
            nativeReply(call, ["status": 409, "headers": [:], "body": ""])
            return
        }
        appleReminderRequest = (id, nil)
        lock.unlock()
        let task = Task { @MainActor [self] in
            defer { finishAppleReminderWork(id) }
            do {
                guard let generation = NativeRuntime.shared.appleReminderProofGeneration()
                else { throw AppleReminderProofError.unavailable }
                let permissionGeneration = reminderPermissionGeneration
                let explicit = explicitAppleReminderConsent
                let requireCurrent = {
                    try Task.checkCancellation()
                    guard self.appleReminderWorkCurrent(id),
                          self.reminderPermissionGeneration == permissionGeneration,
                          NativeRuntime.shared.appleReminderProofGeneration() == generation
                    else { throw AppleReminderProofError.unavailable }
                }
                let (exchange, account) = try await AppleReminderExchange.connected(
                    origin: origin, lane: lane.rawValue, bearer: bearer, generation: generation, requireSession: requireCurrent)
                try requireCurrent()
                let vault = try AppleReminderVault(account)
                let coordinator = AppleReminderCoordinator(exchange: exchange, read: vault.read, save: vault.save,
                                                           requireCurrent: requireCurrent,
                                                           uptime: AppleReminderLease.continuousTime)
                let callback = try NativeRuntime.shared.appleReminderCallback(generation: generation)
                try await coordinator.sync(lane: lane, callback: callback, explicitConsent: explicit)
                try requireCurrent()
                nativeReply(call, ["status": 204, "headers": ["X-MyChef-User": account.id], "body": ""])
            } catch let failure as AppleReminderExchange.Rejected {
                let allowedStatuses = [401, 403, 429, 503]
                nativeReply(call, ["status": allowedStatuses.contains(failure.status) ? failure.status : 503,
                                   "headers": [:], "body": ""])
            } catch {
                nativeReply(call, ["status": 503, "headers": [:], "body": ""])
            }
        }
        lock.lock()
        if appleReminderRequest?.id == id {
            appleReminderRequest = (id, task)
            lock.unlock()
        } else {
            lock.unlock()
            task.cancel()
        }
    }

    private func appleReminderWorkCurrent(_ id: String) -> Bool {
        lock.lock(); defer { lock.unlock() }
        return appleReminderRequest?.id == id
    }

    private func finishAppleReminderWork(_ id: String) {
        lock.lock(); defer { lock.unlock() }
        if appleReminderRequest?.id == id { appleReminderRequest = nil }
    }

    private func cancelAppleReminderWork(_ id: String? = nil) {
        lock.lock()
        guard let active = appleReminderRequest, id == nil || id == active.id else {
            lock.unlock()
            return
        }
        appleReminderRequest = nil
        lock.unlock()
        active.task?.cancel()
    }

    @objc func readShopping(_ call: CAPPluginCall) {
        if !keepPrivateStorageClosed(call) { readShoppingValue(call, publicLane: false) }
    }
    @objc func readPublicShopping(_ call: CAPPluginCall) {
        guard NativeAppIdentity.isPublic(identityLane) else { call.reject("Protected shopping storage is unavailable", "native_storage"); return }
        readShoppingValue(call, publicLane: true)
    }
    private func readShoppingValue(_ call: CAPPluginCall, publicLane: Bool) {
        storageQueue.async { [self] in
            do { if shopping == nil { shopping = try ProtectedShopping(publicLane: publicLane) }; nativeReply(call, try shopping!.read()) }
            catch { call.reject("Protected shopping storage is unavailable", "native_storage") }
        }
    }
    @objc func writeShopping(_ call: CAPPluginCall) {
        if !keepPrivateStorageClosed(call) { writeShoppingValue(call, publicLane: false) }
    }
    @objc func writePublicShopping(_ call: CAPPluginCall) {
        guard NativeAppIdentity.isPublic(identityLane) else { call.reject("Protected shopping storage is unavailable", "native_storage"); return }
        writeShoppingValue(call, publicLane: true)
    }
    private func writeShoppingValue(_ call: CAPPluginCall, publicLane: Bool) {
        storageQueue.async { [self] in
            do {
                guard let raw = call.options["value"], raw is [String: Any] || raw is NSNull else { throw NativeFailure.invalid }
                if shopping == nil { shopping = try ProtectedShopping(publicLane: publicLane) }
                try shopping!.write(expected: call.getString("generation") ?? "", value: raw as? [String: Any]); nativeReply(call)
            } catch { call.reject("Protected shopping storage is unavailable", "native_storage") }
        }
    }
    @objc func clearShopping(_ call: CAPPluginCall) {
        if !keepPrivateStorageClosed(call) { clearShoppingValue(call, publicLane: false) }
    }
    @objc func clearPublicShopping(_ call: CAPPluginCall) {
        guard NativeAppIdentity.isPublic(identityLane) else { call.reject("Protected shopping storage is unavailable", "native_storage"); return }
        clearShoppingValue(call, publicLane: true)
    }
    @objc func pilotShoppingUpdate(_ call: CAPPluginCall) {
        guard NativeAppIdentity.isPublic(identityLane), origin == "https://mychef.dev",
              let step = call.getString("step"), ["inspect", "commit", "retire"].contains(step),
              let id = call.getString("requestId"), UUID(uuidString: id) != nil,
              let access = call.getString("accessToken"), access.range(of: #"\A[a-f0-9]{64}\z"#, options: .regularExpression) != nil
        else { rejectShoppingUpdate(call); return }
        lock.lock()
        let registered = shoppingRequests.count < 32 && shoppingRequests.insert(id).inserted
        lock.unlock()
        guard registered else { rejectShoppingUpdate(call); return }
        storageQueue.async { [self] in
            do {
                guard shoppingRequestCurrent(id) else { throw NativeFailure.invalid }
                let pilot = try ProtectedShopping()
                if shopping == nil { shopping = try ProtectedShopping(publicLane: true) }
                if let shopping, step == "inspect", !pilot.hasSnapshot(),
                   try shopping.hasRecoverableUpdate() == false {
                    finishShoppingRequest(id)
                    nativeReply(call, ["value": NSNull()])
                    return
                }
                Task { [self] in
                    do {
                        let (owner, instance) = try await reviewer.ordinaryShoppingAccount(access)
                        storageQueue.async { [self] in
                            defer { finishShoppingRequest(id) }
                            do {
                                nativeReply(call, try updatePilotShopping(call, step: step, pilot: pilot,
                                                                         owner: owner, instance: instance, id: id))
                            } catch { rejectShoppingUpdate(call) }
                        }
                    } catch {
                        finishShoppingRequest(id)
                        rejectShoppingUpdate(call)
                    }
                }
            } catch {
                finishShoppingRequest(id)
                rejectShoppingUpdate(call)
            }
        }
    }
    private func shoppingRequestCurrent(_ id: String) -> Bool {
        lock.lock(); defer { lock.unlock() }
        return shoppingRequests.contains(id)
    }
    private func finishShoppingRequest(_ id: String) {
        lock.lock(); defer { lock.unlock() }
        shoppingRequests.remove(id)
    }
    private func rejectShoppingUpdate(_ call: CAPPluginCall) {
        call.reject("Protected shopping update is unavailable", "native_storage")
    }
    private func shoppingOwner(_ value: [String: Any]?, _ owner: String, _ instance: String) -> Bool {
        value?["version"] as? Int == 1 && value?["accountId"] as? String == owner &&
            value?["accountInstance"] as? String == instance
    }
    private func updatePilotShopping(_ call: CAPPluginCall, step: String, pilot: ProtectedShopping,
                                     owner: String, instance: String, id: String) throws -> [String: Any] {
        guard let shopping, shoppingRequestCurrent(id) else { throw NativeFailure.invalid }
        let storageChanged = step == "inspect" ? try shopping.preparePendingFor(owner: owner, instance: instance,
            isCurrent: { self.shoppingRequestCurrent(id) }) : false
        let committed = try shopping.pendingReceipt(owner: owner, instance: instance)
        let source = try pilot.read()["value"] as? [String: Any]
        let payload = shoppingOwner(source, owner, instance) ? source?["payload"] as? String : nil
        let receipt = payload.map {
            SHA256.hash(data: Data("\(owner):\(instance):\($0)".utf8))
                .map { String(format: "%02x", $0) }.joined()
        }
        if step == "inspect" {
            var result: [String: Any] = storageChanged ? ["storageChanged": true] : [:]
            if let committed {
                if source != nil && receipt != committed { throw NativeFailure.invalid }
                result["committedReceipt"] = committed
            } else if let source, let receipt {
                result["value"] = source
                result["receipt"] = receipt
            } else {
                result["value"] = NSNull()
            }
            return result
        }
        if step == "retire" {
            guard let committed, call.getString("receipt") == committed else { throw NativeFailure.invalid }
            if source != nil {
                guard receipt == committed, shoppingRequestCurrent(id) else { throw NativeFailure.invalid }
                _ = try pilot.clear()
            }
            guard !pilot.hasSnapshot(), shoppingRequestCurrent(id) else { throw NativeFailure.invalid }
            return ["generation": try shopping.finishUpdate(owner: owner, instance: instance, receipt: committed)]
        }
        guard let payload, let receipt, call.getString("receipt") == receipt else { throw NativeFailure.invalid }
        let current = try shopping.read()["value"] as? [String: Any]
        if let current {
            guard let expected = call.getObject("expected"), shoppingOwner(current, owner, instance),
                  shoppingOwner(expected, owner, instance),
                  current["payload"] as? String == expected["payload"] as? String
            else { throw NativeFailure.invalid }
        } else if !(call.options["expected"] is NSNull) {
            throw NativeFailure.invalid
        }
        guard var proposed = call.getObject("value"), shoppingOwner(proposed, owner, instance),
              let raw = proposed["payload"] as? String,
              let generation = call.getString("generation") else { throw NativeFailure.invalid }
        let destination = try canonicalShoppingSnapshot(raw)
        guard try containsPendingShopping(payload, destination, owner: owner, instance: instance) else {
            throw NativeFailure.invalid
        }
        if let currentPayload = current?["payload"] as? String,
           try containsPendingShopping(currentPayload, destination, owner: owner, instance: instance) == false {
            throw NativeFailure.invalid
        }
        guard try retainsShoppingListData(payload, current?["payload"] as? String, destination) else {
            throw NativeFailure.invalid
        }
        guard shoppingRequestCurrent(id) else { throw NativeFailure.invalid }
        proposed["payload"] = destination
        return ["generation": try shopping.commitUpdate(expected: generation, value: proposed, receipt: receipt)]
    }

    private func canonicalShoppingSnapshot(_ raw: String) throws -> String {
        guard raw.utf8.count <= 8 * 1024 * 1024,
              var snapshot = try JSONSerialization.jsonObject(with: Data(raw.utf8)) as? [String: Any],
              let entries = snapshot["entries"] as? [String: String] else { throw NativeFailure.invalid }
        var normalized: [String: String] = [:]
        for (name, value) in entries {
            if name == "mychef.shopping.suspended" {
                guard value == "1" else { throw NativeFailure.invalid }
                normalized[name] = value
            } else {
                guard let object = try JSONSerialization.jsonObject(with: Data(value.utf8)) as? [String: Any] else {
                    throw NativeFailure.invalid
                }
                let bytes = try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys])
                normalized[name] = String(decoding: bytes, as: UTF8.self)
            }
        }
        snapshot["entries"] = normalized
        return String(decoding: try JSONSerialization.data(withJSONObject: snapshot, options: [.sortedKeys]), as: UTF8.self)
    }

    private func retainsShoppingListData(_ source: String, _ current: String?, _ destination: String) throws -> Bool {
        func listData(_ raw: String, pendingOnly: Bool) throws -> [String: Data] {
            guard let snapshot = try JSONSerialization.jsonObject(with: Data(raw.utf8)) as? [String: Any],
                  let entries = snapshot["entries"] as? [String: String] else { throw NativeFailure.invalid }
            var lists: [String: Data] = [:]
            for (name, value) in entries where name.hasPrefix("mychef.shopping.list.") {
                guard var list = try JSONSerialization.jsonObject(with: Data(value.utf8)) as? [String: Any],
                      let queue = list.removeValue(forKey: "queue") as? [[String: Any]] else { throw NativeFailure.invalid }
                if pendingOnly && queue.isEmpty { continue }
                lists[name] = try JSONSerialization.data(withJSONObject: list, options: [.sortedKeys])
            }
            return lists
        }
        var trusted = try listData(source, pendingOnly: true)
        if let current {
            trusted.merge(try listData(current, pendingOnly: false)) { _, publicList in publicList }
        }
        return try trusted == listData(destination, pendingOnly: false)
    }

    private func containsPendingShopping(_ source: String, _ destination: String,
                                         owner: String, instance: String) throws -> Bool {
        func pendingByWeek(_ raw: String) throws -> [String: [[String: Any]]] {
            guard raw.utf8.count <= 8 * 1024 * 1024,
                  let object = try JSONSerialization.jsonObject(with: Data(raw.utf8)) as? [String: Any],
                  object["version"] as? Int == 1, let values = object["entries"] as? [String: String],
                  let saved = values["mychef.shopping.owner"],
                  let cached = try JSONSerialization.jsonObject(with: Data(saved.utf8)) as? [String: Any],
                  let profile = cached["profile"] as? [String: Any],
                  profile["id"] as? String == owner, profile["accountInstance"] as? String == instance,
                  cached["week"] is String else { throw NativeFailure.invalid }
            let prefix = "mychef.shopping.list.\(owner)."
            var weeks: [String: [[String: Any]]] = [:]
            var keys = Set<String>()
            for (name, rawList) in values where name != "mychef.shopping.owner" && name != "mychef.shopping.suspended" {
                guard name.hasPrefix(prefix) else { throw NativeFailure.invalid }
                let week = String(name.dropFirst(prefix.count))
                guard week.range(of: #"\A[0-9]{4}-[0-9]{2}-[0-9]{2}\z"#, options: .regularExpression) != nil,
                      let list = try JSONSerialization.jsonObject(with: Data(rawList.utf8)) as? [String: Any],
                      let base = list["base"] as? [String: Any], base["week"] as? String == week,
                      try shoppingImportsAllowed(list["privateImports"]), try shoppingImportsAllowed(base["privateImports"]),
                      base["items"] is [Any], base["meals"] is [Any],
                      base["sourceVersion"] is String, let revision = base["revision"] as? NSNumber,
                      CFGetTypeID(revision) != CFBooleanGetTypeID(),
                      revision.doubleValue.rounded(.towardZero) == revision.doubleValue,
                      (0...9007199254740991).contains(revision.doubleValue),
                      let operations = list["queue"] as? [[String: Any]] else { throw NativeFailure.invalid }
                for operation in operations {
                    guard let key = operation["key"] as? String, keys.insert(key).inserted else { throw NativeFailure.invalid }
                }
                weeks[week] = operations
            }
            return weeks
        }
        func edit(_ operation: [String: Any]) throws -> Data {
            guard let change = operation["edit"] as? [String: Any] else { throw NativeFailure.invalid }
            var value: [String: Any] = ["edit": change]
            if let before = operation["before"] { value["before"] = before }
            return try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys])
        }
        let target = try pendingByWeek(destination)
        var carried = Set<String>()
        for (week, previous) in try pendingByWeek(source) {
            if previous.isEmpty { continue }
            guard let proposed = target[week] else { return false }
            var next = 0
            for operation in proposed {
                guard let key = operation["key"] as? String else { return false }
                if next == previous.count || previous[next]["key"] as? String != key { continue }
                guard carried.insert(key).inserted,
                      try edit(previous[next]) == edit(operation) else { return false }
                next += 1
            }
            if next != previous.count { return false }
        }
        return true
    }
    private func shoppingImportsAllowed(_ value: Any?) throws -> Bool {
        guard let value else { return true }
        return try JSONSerialization.data(withJSONObject: [value]) == Data("[false]".utf8)
    }
    private func clearShoppingValue(_ call: CAPPluginCall, publicLane: Bool) {
        storageQueue.async { [self] in
            do { if shopping == nil { shopping = try ProtectedShopping(publicLane: publicLane) }; nativeReply(call, try shopping!.clear()) }
            catch { call.reject("Protected shopping storage is unavailable", "native_storage") }
        }
    }
    @objc func cancelRequest(_ call: CAPPluginCall) {
        lock.lock(); let task = pending.values.first(where: { $0.requestId == call.getString("requestId") })?.task; lock.unlock()
        task?.cancel()
        if let id = call.getString("requestId"), UUID(uuidString: id) != nil {
            cancelAppleReminderWork(id)
        }
        if NativeAppIdentity.isPublic(identityLane), let id = call.getString("requestId"), UUID(uuidString: id) != nil {
            finishShoppingRequest(id)
            Task { [reviewer] in await reviewer.cancel(id) }
        }
        nativeReply(call)
    }
    private func mediaProvider() throws -> NativeMedia {
        if let media = media { return media }
        guard let controller = bridge?.viewController else { throw NativeMediaFailure.unavailable }
        let provider = try NativeMedia(presenter: controller); media = provider; return provider
    }
    @objc func pickPhotos(_ call: CAPPluginCall) {
        DispatchQueue.main.async { [self] in
            do { try mediaProvider().pick(call) }
            catch { call.reject("The photo picker could not be opened", "native_media") }
        }
    }
    @objc func saveExport(_ call: CAPPluginCall) {
        DispatchQueue.main.async { [self] in
            do { try mediaProvider().save(call) }
            catch { call.reject("The download could not be saved", "native_media") }
        }
    }
    @objc func openExternal(_ call: CAPPluginCall) {
        do {
            let url = try NativeMedia.external(call.getString("url") ?? "")
            DispatchQueue.main.async {
                UIApplication.shared.open(url, options: [:]) { opened in
                    if opened { nativeReply(call) } else { call.reject("This link could not be opened", "native_media") }
                }
            }
        } catch { call.reject("This link could not be opened", "native_media") }
    }
    @objc func billingQuotes(_ call: CAPPluginCall) {
        guard previewBillingAllowed(call) else { return }
        Task { @MainActor in
            do { nativeReply(call, ["quotes": try await NativeSubscriptions.quotes(call)]) }
            catch { call.reject("Subscription offers are unavailable", "native_billing") }
        }
    }
    @objc func billingPrepare(_ call: CAPPluginCall) {
        guard previewBillingAllowed(call) else { return }
        Task { @MainActor in
            do { nativeReply(call, ["ready": try await NativeSubscriptions.prepare(call, origin: self.origin)]) }
            catch { nativeReply(call, ["ready": false]) }
        }
    }
    @objc func billingPurchase(_ call: CAPPluginCall) {
        guard previewBillingAllowed(call) else { return }
        Task { @MainActor in
            do { nativeReply(call, try await NativeSubscriptions.purchase(call, origin: self.origin)) }
            catch { call.reject("The store result is unavailable", "native_billing") }
        }
    }
    @objc func billingUnfinished(_ call: CAPPluginCall) {
        guard previewBillingAllowed(call) else { return }
        Task { @MainActor in
            observePurchases()
            do { nativeReply(call, ["receipts": try await NativeSubscriptions.receipts(restore: false)]) }
            catch { call.reject("Purchase status is unavailable", "native_billing") }
        }
    }
    @MainActor private func observePurchases() {
        guard purchaseObserver == nil else { return }
        // Only start after the authenticated server status allows recovery.
        // Treat updates as wakeups. Proof is pulled through the guarded bridge.
        purchaseObserver = Task { @MainActor [weak self] in
            for await update in StoreKit.Transaction.updates {
                guard !Task.isCancelled else { return }
                guard case .verified(let transaction) = update,
                      transaction.productType == .autoRenewable,
                      transaction.appAccountToken != nil,
                      let self = self else { continue }
                self.purchaseUpdated = true
                self.notifyListeners("runtime", data: [:])
            }
        }
    }
    @objc func billingRestore(_ call: CAPPluginCall) {
        guard previewBillingAllowed(call) else { return }
        Task { @MainActor in
            do { nativeReply(call, ["receipts": try await NativeSubscriptions.receipts(restore: true)]) }
            catch { call.reject("The store could not restore the purchase", "native_billing") }
        }
    }
    @objc func billingFinish(_ call: CAPPluginCall) {
        guard previewBillingAllowed(call) else { return }
        Task { @MainActor in
            do { try await NativeSubscriptions.finish(call); nativeReply(call) }
            catch { call.reject("The store could not finish the purchase", "native_billing") }
        }
    }

    private func retireAppleCheckout() {
        lock.lock()
        appleCheckoutGeneration = UUID()
        lock.unlock()
    }

    private func checkoutGeneration() -> UUID {
        lock.lock()
        defer { lock.unlock() }
        return appleCheckoutGeneration
    }

    @MainActor private func publicAppleCheckoutContext(_ call: CAPPluginCall, generation: UUID) throws
        -> (client: PublicAppleCheckout, bearer: String, owner: String, isCurrent: @MainActor () -> Bool) {
        guard NativeAppIdentity.isPublic(identityLane), let origin,
              let bearer = call.getString("accessToken"), let owner = call.getString("owner")
        else { throw NativeFailure.invalid }
        let current: @MainActor () -> Bool = { [weak self] in
            guard let self, self.checkoutGeneration() == generation,
                  UIApplication.shared.applicationState == .active
            else { return false }
            return self.bridge?.viewController?.viewIfLoaded?.window?.windowScene?.activationState == .foregroundActive
        }
        guard current() else { throw NativeFailure.invalid }
        if let appleCheckout { return (appleCheckout, bearer, owner, current) }
        let client = try PublicAppleCheckout(lane: identityLane, origin: origin)
        appleCheckout = client
        return (client, bearer, owner, current)
    }

    @objc func readPublicAppleOffers(_ call: CAPPluginCall) {
        let generation = checkoutGeneration()
        Task { @MainActor [self] in
            do {
                let context = try publicAppleCheckoutContext(call, generation: generation)
                let plans = try await context.client.availableOffers(bearer: context.bearer, owner: context.owner,
                                                                     generation: generation, isCurrent: context.isCurrent)
                guard context.isCurrent() else { throw NativeFailure.invalid }
                if let plans {
                    let displayed = plans.offers.map { ["interval": $0.interval.rawValue, "priceMicros": $0.priceMicros] as [String: Any] }
                    nativeReply(call, ["terms": ["owner": context.owner, "currency": "EUR", "offers": displayed,
                                                 "ticket": plans.ticket]])
                } else {
                    nativeReply(call, ["terms": NSNull()])
                }
            } catch {
                call.reject("Subscription plans are unavailable", "native_subscription_offers")
            }
        }
    }

    @objc func purchasePublicAppleSubscription(_ call: CAPPluginCall) {
        let generation = checkoutGeneration()
        Task { @MainActor [self] in
            do {
                let context = try publicAppleCheckoutContext(call, generation: generation)
                guard let ticket = call.getString("ticket"),
                      let interval = call.getString("interval").flatMap(PublicAppleCheckout.Interval.init(rawValue:)),
                      let priceMicros = call.options["priceMicros"] as? Int
                else { throw NativeFailure.invalid }
                let offer = PublicAppleCheckout.DisplayedOffer(interval: interval, priceMicros: priceMicros)
                let result = try await context.client.purchase(ticket: ticket, offer: offer, bearer: context.bearer,
                                                               owner: context.owner, generation: generation,
                                                               isCurrentForeground: context.isCurrent)
                guard context.isCurrent() else { throw NativeFailure.invalid }
                nativeReply(call, ["status": result.rawValue])
            } catch {
                call.reject("Subscription purchase is unavailable", "native_subscription_purchase")
            }
        }
    }

    @objc func invalidatePublicAppleCheckout(_ call: CAPPluginCall) {
        if NativeAppIdentity.isPublic(identityLane) { retireAppleCheckout() }
        nativeReply(call)
    }

    @objc func restorePublicSubscription(_ call: CAPPluginCall) {
        Task { @MainActor [self] in
            guard NativeAppIdentity.isPublic(identityLane), origin == "https://mychef.dev",
                  !publicSubscriptionRestorePending, let email = call.getString("email"),
                  let password = call.getString("password") else {
                call.reject("Subscription restore is unavailable", "native_subscription_restore")
                return
            }
            publicSubscriptionRestorePending = true
            defer { publicSubscriptionRestorePending = false }
            do {
                let restored = try await PublicAppleSubscriberRecovery.restore(email: email, password: password)
                nativeReply(call, ["restored": restored])
            } catch {
                call.reject("Subscription restore is unavailable", "native_subscription_restore")
            }
        }
    }
    @objc func publicImage(_ call: CAPPluginCall) {
        guard let http = http, let value = call.getString("url"), value.count <= 4096, let parts = URLComponents(string: value),
              parts.scheme == "https", parts.host == "res.cloudinary.com", parts.user == nil, parts.password == nil,
              parts.fragment == nil, parts.port == nil || parts.port == 443, let url = parts.url else {
            call.reject("The photo is unavailable", "native_media"); return
        }
        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 60)
        request.httpMethod = "GET"; request.httpShouldHandleCookies = false
        request.setValue("image/jpeg,image/png,image/webp", forHTTPHeaderField: "Accept")
        lock.lock()
        guard pending.count < 32 else { lock.unlock(); call.reject("The photo is unavailable", "native_media"); return }
        let task = http.dataTask(with: request)
        pending[task.taskIdentifier] = NativeRequestState(call, UUID().uuidString.lowercased(), task, image: true)
        lock.unlock(); task.resume()
    }
    @objc func cancelMedia(_ call: CAPPluginCall) {
        lock.lock()
        let tasks = pending.values.filter { $0.image || $0.task.currentRequest?.url?.path.hasPrefix("/api/native/v1/personal-photos/") == true || $0.task.currentRequest?.url?.path.hasPrefix("/api/native/app/v1/personal-photos/") == true }.map { $0.task }
        lock.unlock(); tasks.forEach { $0.cancel() }
        DispatchQueue.main.async { [self] in
            do {
                try mediaProvider().cancel { cleaned in
                    if cleaned { nativeReply(call) } else { call.reject("Private file cleanup could not be completed", "native_media") }
                }
            } catch { call.reject("Private file cleanup could not be completed", "native_media") }
        }
    }
    func shutdown() {
        if let runtimeObserver = runtimeObserver { NotificationCenter.default.removeObserver(runtimeObserver) }
        runtimeObserver = nil;
        purchaseObserver?.cancel(); purchaseObserver = nil
        if let appleCheckoutObserver { NotificationCenter.default.removeObserver(appleCheckoutObserver) }
        appleCheckoutObserver = nil
        retireAppleCheckout()
        cancelAppleReminderWork()
        http?.invalidateAndCancel()
        lock.lock()
        shoppingRequests.removeAll()
        lock.unlock()
        Task { [reviewer] in await reviewer.close() }
        DispatchQueue.main.async { [media = self.media] in media?.cancel { _ in } }
    }
    public func urlSession(_ session: URLSession, task: URLSessionTask, willPerformHTTPRedirection response: HTTPURLResponse,
                           newRequest request: URLRequest, completionHandler: @escaping (URLRequest?) -> Void) {
        completionHandler(nil)
    }
    public func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                           completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        // Keep OS certificate validation; bearer APIs never negotiate a saved
        // password, client certificate or interactive authentication prompt.
        completionHandler(challenge.protectionSpace.authenticationMethod == NSURLAuthenticationMethodServerTrust
                          ? .performDefaultHandling : .cancelAuthenticationChallenge, nil)
    }
    public func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive response: URLResponse,
                           completionHandler: @escaping (URLSession.ResponseDisposition) -> Void) {
        lock.lock(); defer { lock.unlock() }
        guard let state = pending[dataTask.taskIdentifier], let response = response as? HTTPURLResponse,
              !(300...399).contains(response.statusCode),
              !state.image || (200...299).contains(response.statusCode),
              response.expectedContentLength <= Int64(state.image ? 8 * 1024 * 1024 : maximumResponse) else { completionHandler(.cancel); return }
        state.response = response; completionHandler(.allow)
    }
    public func urlSession(_ session: URLSession, dataTask: URLSessionDataTask, didReceive data: Data) {
        lock.lock(); defer { lock.unlock() }
        guard let state = pending[dataTask.taskIdentifier] else { dataTask.cancel(); return }
        if state.bytes.count + data.count > (state.image ? 8 * 1024 * 1024 : maximumResponse) { dataTask.cancel(); return }
        state.bytes.append(data)
    }
    public func urlSession(_ session: URLSession, task: URLSessionTask, didCompleteWithError error: Error?) {
        lock.lock(); let state = pending.removeValue(forKey: task.taskIdentifier); lock.unlock()
        guard let state = state else { return }
        guard error == nil, let response = state.response else { state.call.reject("The private API request failed", "native_request"); return }
        if state.image {
            let mime = response.value(forHTTPHeaderField: "Content-Type")?.split(separator: ";").first?.trimmingCharacters(in: .whitespaces).lowercased() ?? ""
            guard ["image/jpeg", "image/png", "image/webp"].contains(mime) else { state.call.reject("The photo is unavailable", "native_media"); return }
            nativeReply(state.call, ["mimeType": mime, "data": state.bytes.base64EncodedString()]); return
        }
        var headers: [String: String] = [:]
        for (key, value) in response.allHeaderFields {
            if let key = key as? String, safeResponseHeaders.contains(key.lowercased()), let value = value as? String { headers[key] = value }
        }
        nativeReply(state.call, ["status": response.statusCode, "headers": headers, "body": state.bytes.base64EncodedString()])
    }
}

final class MyChefBridgeViewController: CAPBridgeViewController {
    private let nativePlugin = MyChefNativePlugin()
    override func capacitorDidLoad() {
        bridge?.registerPluginInstance(nativePlugin)
        #if targetEnvironment(simulator)
        if nativePlugin.isReminderFixture && ProcessInfo.processInfo.arguments.contains("--mychef-reminder-fixture") {
            runReminderFixture()
        }
        #endif
        #if targetEnvironment(simulator) && MYCHEF_BILLING_SIMULATOR
        if ProcessInfo.processInfo.arguments.contains("--mychef-billing-fixture") {
            runBillingFixture(remaining: 120)
        }
        #endif
    }

    #if targetEnvironment(simulator)
    private func runReminderFixture() {
        let file = FileManager.default.temporaryDirectory.appendingPathComponent("mychef-reminder-fixture.json")
        guard let data = try? Data(contentsOf: file), data.count < 1024,
              let input = (try? JSONSerialization.jsonObject(with: data)) as? [String: String],
              let email = input["email"], email.hasSuffix("@example.test"),
              let password = input["password"], let reference = input["reference"],
              let target = input["target"], let meal = input["mealTitle"],
              let expected = try? JSONSerialization.data(withJSONObject: [target, meal]),
              let weekAndMeal = String(data: expected, encoding: .utf8),
              let credentials = try? JSONSerialization.data(withJSONObject: [email, password]),
              let json = String(data: credentials, encoding: .utf8) else { return }
        try? FileManager.default.removeItem(at: file)
        NativeRuntime.shared.receiveReminder(reference)
        func login(_ remaining: Int) {
            guard remaining > 0 else { return }
            self.webView?.evaluateJavaScript("""
                (() => {
                  const form = document.querySelector('#sign-in-email')?.form;
                  const password = form?.querySelector('input[autocomplete=current-password]');
                  const email = form?.querySelector('#sign-in-email');
                  if (!form || !password || !email) return false;
                  const credentials = \(json);
                  for (const [index, input] of [email, password].entries()) {
                    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value').set.call(input, credentials[index]);
                    input.dispatchEvent(new Event('input', {bubbles:true}));
                  }
                  setTimeout(() => form.requestSubmit(), 1500);
                  return true;
                })();
                """) { result, _ in
                if result as? Bool == true {
                    self.checkReminderFixtureUI(weekAndMeal, in: file.deletingLastPathComponent(), attempts: 40)
                } else {
                    DispatchQueue.main.asyncAfter(deadline: .now() + 1) { login(remaining - 1) }
                }
            }
        }
        DispatchQueue.main.asyncAfter(deadline: .now() + 1) { login(30) }
    }

    private func checkReminderFixtureUI(_ expected: String, in directory: URL, attempts: Int) {
        guard attempts > 0 else { return }
        let accessibilityText = webView?.traitCollection.preferredContentSizeCategory.isAccessibilityCategory == true
        webView?.evaluateJavaScript("""
            (() => {
              const [week, meal] = \(expected);
              const current = new URLSearchParams(location.search);
              const profile = [...document.querySelectorAll('nav button')].find(button => button.textContent.trim() === 'Profile');
              const check = document.documentElement.dataset;
              if (!check.reminderFixtureOpened) {
                const meals = [...document.querySelectorAll('.recipe-card h3')];
                if (current.get('week') !== week || !meals.some(title => title.textContent === meal) || !profile) return null;
                check.reminderFixtureOpened = 'true';
                profile.click();
                return null;
              }
              const panel = document.querySelector('.planning-reminders');
              if (!panel || !panel.querySelector('.reminder-device-actions')) return null;
              panel.open = true;
              const controls = [...panel.querySelectorAll('summary, p, label, input:not([type=checkbox]), select, button')];
              const root = document.documentElement;
              const size = root.style.fontSize;
              const fonts = () => controls.map(node => parseFloat(getComputedStyle(node).fontSize));
              const system = fonts();
              const systemFits = panel.scrollWidth <= panel.clientWidth + 1 && root.scrollWidth <= innerWidth + 1;
              if (!\(accessibilityText) || parseFloat(getComputedStyle(root).fontSize) < 24) return null;
              try {
                root.style.fontSize = '100%';
                const normal = fonts();
                root.style.fontSize = '200%';
                const doubled = fonts();
                return {weekAndMeal: true, scaledControls: normal.length > 0 &&
                  normal.every((font, index) => doubled[index] === 2 * font) && panel.scrollWidth <= panel.clientWidth,
                  systemTextSize: normal.length > 0 && systemFits &&
                    normal.every((font, index) => system[index] >= 1.45 * font)};
              } finally {
                root.style.fontSize = size;
              }
            })();
            """) { result, _ in
            if let proof = result as? [String: Bool], let data = try? JSONSerialization.data(withJSONObject: proof) {
                try? data.write(to: directory.appendingPathComponent("mychef-reminder-result.json"), options: .atomic)
            } else {
                DispatchQueue.main.asyncAfter(deadline: .now() + 1) {
                    self.checkReminderFixtureUI(expected, in: directory, attempts: attempts - 1)
                }
            }
        }
    }
    #endif



    #if targetEnvironment(simulator) && MYCHEF_BILLING_SIMULATOR
    private func reportBillingFixtureStage(_ stage: String) {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent("mychef-ios-billing-stage.txt")
        try? Data(stage.utf8).write(to: url, options: .atomic)
    }

    private func runBillingFixture(remaining: Int) {
        let fixtureOrigin = nativePlugin.billingFixtureOrigin
        func retry(_ stage: String) {
            if remaining == 0 {
                if fixtureOrigin { reportBillingFixtureStage(stage) }
                return
            }
            DispatchQueue.main.asyncAfter(deadline: .now() + 0.25) { [weak self] in
                self?.runBillingFixture(remaining: remaining - 1)
            }
        }
        if remaining == 120 && fixtureOrigin { reportBillingFixtureStage("waiting-for-webview") }
        guard fixtureOrigin, let view = webView,
              view.url?.scheme == "capacitor", view.url?.host == "localhost" else {
            retry("waiting-for-webview")
            return
        }
        guard view.traitCollection.preferredContentSizeCategory.isAccessibilityCategory else {
            retry("waiting-for-system-text")
            return
        }
        // A URL can be visible while WebKit is still replacing the document.
        // Keep the one-use input on disk until the correct form and bridge load.
        view.evaluateJavaScript("""
            document.readyState === "complete" &&
              !!document.querySelector("#sign-in-email")?.form &&
              typeof window.Capacitor?.nativePromise === "function"
            """) { [weak self, weak view] value, error in
            guard let self, let view else { return }
            guard error == nil, value as? Bool == true,
                  view.url?.scheme == "capacitor", view.url?.host == "localhost" else {
                retry("waiting-for-sign-in")
                return
            }
            self.executeBillingFixture(in: view)
        }
    }

    private func executeBillingFixture(in view: WKWebView) {
        let directory = FileManager.default.temporaryDirectory
        let file = directory.appendingPathComponent("mychef-ios-billing-input.json")
        reportBillingFixtureStage("fixture-input")
        guard let attributes = try? file.resourceValues(forKeys: [.isRegularFileKey, .isSymbolicLinkKey, .fileSizeKey]),
              attributes.isRegularFile == true, attributes.isSymbolicLink == false,
              let size = attributes.fileSize, size > 0, size <= 1024,
              let data = try? Data(contentsOf: file),
              let input = (try? JSONSerialization.jsonObject(with: data)) as? [String: Any],
              Set(input.keys) == ["email", "password", "proofKey", "expiresAt"],
              let email = input["email"] as? String, email.hasSuffix("@example.test"),
              let password = input["password"] as? String, !password.isEmpty,
              let key = input["proofKey"] as? String,
              key.range(of: "^[A-Za-z0-9_-]{43}$", options: .regularExpression) != nil,
              let expiry = input["expiresAt"] as? NSNumber,
              Date(timeIntervalSince1970: expiry.doubleValue / 1000) > Date(),
              let asset = Bundle.main.url(forResource: "mychef-ios-billing-fixture", withExtension: "js", subdirectory: "public/app"),
              let source = try? String(contentsOf: asset, encoding: .utf8),
              let inputJSON = String(data: data, encoding: .utf8) else { return }
        do { try FileManager.default.removeItem(at: file) } catch { return }
        reportBillingFixtureStage("web-script")
        view.callAsyncJavaScript(source, arguments: ["fixtureJSON": inputJSON], in: nil, in: .page) { [weak self] result in
            let value: Any
            switch result {
            case .success(let raw):
                guard let json = raw as? String, json.utf8.count <= 256,
                      let parsed = try? JSONSerialization.jsonObject(with: Data(json.utf8)) else {
                    self?.reportBillingFixtureStage("web-result")
                    return
                }
                value = parsed
            case .failure(let error):
                let nsError = error as NSError
                let stage = nsError.domain == WKErrorDomain && (1...99).contains(nsError.code)
                    ? "webkit-\(nsError.code)" : "web-error"
                self?.reportBillingFixtureStage(stage)
                return
            }
            if let failure = value as? [String: String], Set(failure.keys) == ["failedStage"],
               let stage = failure["failedStage"], [
                "sign-in-form", "fake-store", "sign-in", "terms", "system-text", "checkout", "restore"
               ].contains(stage) {
                self?.reportBillingFixtureStage(stage)
                return
            }
            guard let proof = value as? [String: Bool],
                  Set(proof.keys) == ["terms", "systemTextSize", "checkout", "restore"], proof.values.allSatisfy({ $0 }),
                  let output = try? JSONSerialization.data(withJSONObject: proof) else {
                self?.reportBillingFixtureStage("web-result")
                return
            }
            try? output.write(to: directory.appendingPathComponent("mychef-ios-billing-result.json"), options: .atomic)
        }
    }
    #endif
    deinit { nativePlugin.shutdown() }
}
