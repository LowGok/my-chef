import Foundation
import UIKit
import Network
import UserNotifications

// Process-only handoff. Do not forward account URLs to Capacitor's delegate
// proxies: those retain a lastURL and broadcast the unredacted proof.
final class NativeRuntime {
    static let shared = NativeRuntime()
    static let changed = Notification.Name("MyChefRuntimeChanged")
    private var link: String?
    private var received = -Double.infinity
    private var reminder: String?
    private var reminderReceived = -Double.infinity
    private var lastNotificationTap: (reference: String, time: TimeInterval)?
    private var reminderEnabled = false
    private var reminderProofState = AppleReminderProofState()
    private var online = true
    private let network = NWPathMonitor()
    private var observers: [NSObjectProtocol] = []
    private init() {
        network.pathUpdateHandler = { [weak self] path in
            DispatchQueue.main.async { self?.online = path.status == .satisfied; self?.signal() }
        }
        network.start(queue: DispatchQueue(label: "com.gkldevelopment.mychef.connectivity"))
        for name in [UIApplication.didBecomeActiveNotification, UIApplication.willResignActiveNotification,
                     UIContentSizeCategory.didChangeNotification] {
            observers.append(NotificationCenter.default.addObserver(forName: name, object: nil, queue: .main) { [weak self] _ in self?.signal() })
        }
    }
    private func signal() { NotificationCenter.default.post(name: Self.changed, object: nil) }
    func receive(_ url: URL) {
        let value = url.absoluteString
        link = value.count <= 512 ? value : nil; received = ProcessInfo.processInfo.systemUptime; signal()
    }
    func receiveReminder(_ reference: String) {
        guard reference.range(of: "^[a-f0-9]{32}$", options: .regularExpression) != nil else { return }
        reminder = reference
        reminderReceived = ProcessInfo.processInfo.systemUptime
        signal()
    }

    func receiveReminderResponse(_ response: UNNotificationResponse?) {
        guard let response, response.actionIdentifier == UNNotificationDefaultActionIdentifier,
              let reference = response.notification.request.content.userInfo["reminder"] as? String,
              reference.range(of: "^[a-f0-9]{32}$", options: .regularExpression) != nil else { return }
        let now = ProcessInfo.processInfo.systemUptime
        // UIKit can report one launch to both delegates.
        if let last = lastNotificationTap, last.reference == reference, now - last.time < 1 { return }
        lastNotificationTap = (reference, now)
        receiveReminder(reference)
    }

    #if targetEnvironment(simulator)
    func startFixtureReminderRegistration() {
        guard !reminderEnabled else { return }
        reminderEnabled = true
        reminderProofState.replaceToken(Data(repeating: 0xaa, count: 32))
        signal()
    }
    #endif

    func startReminderRegistration() {
        if !reminderEnabled {
            reminderEnabled = true
            UIApplication.shared.registerForRemoteNotifications()
        }
    }

    func stopReminderRegistration() {
        reminderEnabled = false
        reminderProofState.replaceToken(nil)
        UIApplication.shared.unregisterForRemoteNotifications()
    }

    func reminderRegistered(_ data: Data) {
        guard reminderEnabled, (16...256).contains(data.count) else { return }
        reminderProofState.replaceToken(data)
        signal()
    }

    func reminderRegistrationFailed() {
        guard reminderEnabled else { return }
        reminderProofState.replaceToken(nil)
        signal()
    }

    func currentReminderToken() -> String? {
        reminderEnabled ? reminderProofState.tokenForCurrentLane : nil
    }

    static func reminderPermissionAllows(_ status: UNAuthorizationStatus) -> Bool {
        status == .authorized || status == .provisional || status == .ephemeral
    }

    @MainActor func appleReminderProofGeneration() -> UUID? {
        reminderEnabled ? reminderProofState.activeGeneration : nil
    }

    @MainActor func appleReminderCallback(generation: UUID) throws -> Data {
        guard reminderEnabled else { throw AppleReminderProofError.unavailable }
        return try reminderProofState.callback(generation: generation)
    }

    @MainActor func appleReminderProof(_ challenge: AppleReminderChallenge, generation: UUID) async throws -> AppleReminderChallenge.Response {
        try await requireAppleReminderConsent(generation: generation)
        return try reminderProofState.response(to: challenge, generation: generation,
                                               uptime: AppleReminderLease.continuousTime())
    }

    @MainActor func requireAppleReminderConsent(generation: UUID) async throws {
        let settings = await UNUserNotificationCenter.current().notificationSettings()
        try Task.checkCancellation()
        guard reminderEnabled, reminderProofState.activeGeneration == generation else {
            throw AppleReminderProofError.unavailable
        }
        guard Self.reminderPermissionAllows(settings.authorizationStatus) else {
            stopReminderRegistration()
            throw AppleReminderProofError.unavailable
        }
    }

    func snapshot(origin: String, lane: String = "preview") -> [String:Any] {
        var value: [String:Any] = ["active": UIApplication.shared.applicationState == .active, "online": online, "back": false]
        if let link = link, (0...300).contains(ProcessInfo.processInfo.systemUptime - received) {
            if NativeAppIdentity.appOpeningLink(lane: lane, value: link) { value["link"] = link }
            else if let url = URLComponents(string: link), url.query == nil,
               let fragment = url.fragment, fragment.range(of: "^[A-Za-z0-9_-]{43}$", options: .regularExpression) != nil,
               ["/app/signup", "/app/verify-email", "/app/change-email", "/app/reset-password"].contains(url.percentEncodedPath),
               link == origin + url.percentEncodedPath + "#" + fragment {
                value["link"] = link
            } else { value["invalidLink"] = true }
        }
        if let reminder, (0...300).contains(ProcessInfo.processInfo.systemUptime - reminderReceived) {
            value["reminder"] = reminder
        }
        reminder = nil
        link = nil
        return value
    }
}

// The OS application identity is separate from display and Keychain service names.
enum NativeAppIdentity {
    private static let publicOrigin = "https://mychef.dev"
    private static let policyPath = "/api/native/v1/identity-status"

    static func isPublic(_ lane: String) -> Bool {
        lane == "public-app"
    }

    static func apiOrigin(bundle: String?, lane: String, value: String) -> String? {
        guard matches(bundle: bundle, lane: lane) else { return nil }
        if isPublic(lane) { return value == publicOrigin ? publicOrigin : nil }
        guard let url = URLComponents(string: value), url.scheme == "https", let host = url.host,
              host == "localhost" || host.range(of: #"^[a-z0-9-]+\.tail[a-z0-9]+\.ts\.net$"#, options: .regularExpression) != nil,
              url.user == nil, url.password == nil, url.path.isEmpty, url.query == nil, url.fragment == nil,
              url.port.map({ (1...65535).contains($0) }) ?? true else { return nil }
        return value
    }

    // Public account traffic requires the separate lane-bound storage and login flow.
    static func allowsPublicProbe(lane: String, method: String, path: String, headerNames: [String], body: String?) -> Bool {
        if !isPublic(lane) { return true }
        return method == "GET" && path == policyPath && body == nil &&
            (headerNames.isEmpty || headerNames == ["accept"])
    }

    static func appOpeningLink(lane: String, value: String) -> Bool {
        (lane == "app" || isPublic(lane)) && value == publicOrigin + "/app/open"
    }
    static let ordinaryPrefix = "/api/native/v1/ordinary/"
    static let subscriberPrefix = "/api/native/v1/subscription/"

    static func publicSubscriberStatusPath(lane: String, method: String, logicalPath: String) -> String? {
        guard isPublic(lane), method == "POST", logicalPath == subscriberPrefix + "status" else { return nil }
        return "/api/native/app/v1/subscription/status"
    }

    static func publicOrdinaryPath(lane: String, method: String, logicalPath: String) -> String? {
        guard isPublic(lane), logicalPath.hasPrefix(ordinaryPrefix) else { return nil }
        let route = String(logicalPath.dropFirst(ordinaryPrefix.count))
        let parts = route.split(separator: "?", maxSplits: 1, omittingEmptySubsequences: false)
        guard let first = parts.first, parts.count == 1 || first == "menus" else { return nil }
        let suffix = String(first)
        let allowed: Bool
        switch suffix {
        case "session": allowed = method == "GET" || method == "POST"
        case "profile", "planning-reminders": allowed = method == "GET" || method == "PUT"
        case "planning-reminders/installation": allowed = method == "DELETE"
        case "menus": allowed = method == "GET"
        case "email/verification/resend", "email/verification/confirm": allowed = method == "POST"
        case "login", "refresh", "logout", "account/deletion", "planning-reminders/open": allowed = method == "POST"
        default:
            let detail = suffix.range(of: #"^(?:menus|recipes)/[1-9][0-9]{0,18}$"#, options: .regularExpression) != nil
            let shopping = suffix.range(of: #"^shopping/[0-9]{4}-[0-9]{2}-[0-9]{2}$"#, options: .regularExpression) != nil
            let plannerRecord = suffix.range(of: #"^planner-permissions/[a-f0-9]{32}$"#, options: .regularExpression) != nil
            let plannerAction = suffix.range(of: #"^planner-permissions/[a-f0-9]{32}/(?:prepare|allow)$"#, options: .regularExpression) != nil
            allowed = (method == "GET" && (detail || shopping || plannerRecord))
                || (method == "PUT" && shopping)
                || (method == "DELETE" && plannerRecord)
                || (method == "POST" && plannerAction)
        }
        return allowed ? "/api/native/app/v1/" + route : nil
    }
    static func apiPath(lane: String, logicalPath: String) -> String? {
        let prefix = "/api/native/v1/"
        guard logicalPath.hasPrefix(prefix), lane == "preview" || lane == "app" || isPublic(lane) else { return nil }
        return lane != "preview" ? "/api/native/app/v1/" + String(logicalPath.dropFirst(prefix.count)) : logicalPath
    }
    static func matches(bundle: String?, lane: String) -> Bool {
        switch lane {
        case "preview": return bundle == "com.gkldevelopment.mychef.preview"
        case "app", "public-app": return bundle == "dev.mychef.app"
        default: return false
        }
    }
}
