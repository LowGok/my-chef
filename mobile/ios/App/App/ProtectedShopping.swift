import Foundation
import Security
import CryptoKit

private enum ShoppingFailure: Error { case unavailable }
private struct ShoppingEnvelope: Codable {
    let version: Int
    let accountId: String
    let accountInstance: String
    let ciphertext: Data
}

private struct ShoppingRecoveryCopy: Equatable {
    let owner: String
    let instance: String
    let payload: String
    let receipt: String?

    func matches(owner: String, instance: String) -> Bool {
        self.owner == owner && self.instance == instance
    }

    static func == (left: Self, right: Self) -> Bool {
        left.matches(owner: right.owner, instance: right.instance) && left.receipt == right.receipt &&
            left.payload.utf8.elementsEqual(right.payload.utf8)
    }

    var value: [String: Any] {
        ["version": 1, "accountId": owner, "accountInstance": instance, "payload": payload]
    }
}

final class ProtectedShopping {
    private let publicLane: Bool
    private let service: String
    private let directory: URL
    private let held: ProtectedShopping?
    private let filePrefix: String
    private var generation = UUID().uuidString.lowercased()
    private var file: URL { directory.appendingPathComponent("\(filePrefix).v1") }
    private var marker: URL { directory.appendingPathComponent("\(filePrefix)-erased.v1") }
    private var query: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword, kSecAttrService as String: service,
         kSecAttrAccount as String: "key", kSecAttrSynchronizable as String: false]
    }
    convenience init(publicLane: Bool = false) throws {
        try self.init(publicLane: publicLane, recoverySlot: false)
    }
    private init(publicLane: Bool, recoverySlot: Bool) throws {
        self.publicLane = publicLane
        service = recoverySlot ? "dev.mychef.app.public.shopping.recovery.v1" :
            publicLane ? "dev.mychef.app.public.shopping.v1" : "com.gkldevelopment.mychef.preview.shopping.v1"
        filePrefix = recoverySlot ? "shopping-recovery" : "shopping"
        let manager = FileManager.default
        let name = publicLane ? "MyChefPublicNative" : "MyChefNative"
        var directory = try manager.url(for: .applicationSupportDirectory, in: .userDomainMask,
                                        appropriateFor: nil, create: true).appendingPathComponent(name, isDirectory: true)
        try manager.createDirectory(at: directory, withIntermediateDirectories: true,
                                    attributes: [.protectionKey: FileProtectionType.complete])
        var values = URLResourceValues(); values.isExcludedFromBackup = true
        try directory.setResourceValues(values); self.directory = directory
        held = publicLane && !recoverySlot ? try ProtectedShopping(publicLane: true, recoverySlot: true) : nil
    }
    private func key(create: Bool) throws -> SymmetricKey {
        var input = query; input[kSecReturnData as String] = true; input[kSecMatchLimit as String] = kSecMatchLimitOne
        var output: CFTypeRef?
        let status = SecItemCopyMatching(input as CFDictionary, &output)
        if status == errSecSuccess, let data = output as? Data, data.count == 32 { return SymmetricKey(data: data) }
        guard status == errSecItemNotFound, create else { throw ShoppingFailure.unavailable }
        let key = SymmetricKey(size: .bits256)
        var attributes = query
        attributes[kSecValueData as String] = key.withUnsafeBytes { Data($0) }
        attributes[kSecAttrAccessible as String] = kSecAttrAccessibleWhenUnlockedThisDeviceOnly
        guard SecItemAdd(attributes as CFDictionary, nil) == errSecSuccess else { throw ShoppingFailure.unavailable }
        return key
    }
    private func aad(_ owner: String, _ instance: String, version: Int = 1) throws -> Data {
        guard owner.range(of: "^[0-9]{1,20}$", options: .regularExpression) != nil,
              instance.range(of: "^[a-f0-9]{32}$", options: .regularExpression) != nil else { throw ShoppingFailure.unavailable }
        return Data("mychef:shopping:v\(version):\(owner):\(instance)".utf8)
    }
    private func eraseContent() throws {
        // Marker first: interruption can never expose the prior encrypted file.
        try Data([1]).write(to: marker, options: [.atomic, .completeFileProtection])
        let status = SecItemDelete(query as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { throw ShoppingFailure.unavailable }
        if FileManager.default.fileExists(atPath: file.path) { try FileManager.default.removeItem(at: file) }
    }
    private func envelope() throws -> ShoppingEnvelope? {
        guard hasSnapshot() else { return nil }
        let size = try file.resourceValues(forKeys: [.fileSizeKey]).fileSize ?? 0
        guard size <= 12 * 1024 * 1024 else { throw ShoppingFailure.unavailable }
        return try JSONDecoder().decode(ShoppingEnvelope.self, from: Data(contentsOf: file))
    }
    private func readContents() throws -> (value: [String: Any], receipt: String?)? {
        guard let envelope = try envelope() else { return nil }
        let version = envelope.version
        let limit = 8 * 1024 * 1024 + 28 + (version == 2 ? 64 : 0)
        guard version == 1 || (publicLane && version == 2), envelope.ciphertext.count <= limit else {
            throw ShoppingFailure.unavailable
        }
        let bytes = try AES.GCM.open(AES.GCM.SealedBox(combined: envelope.ciphertext), using: key(create: false),
                                     authenticating: aad(envelope.accountId, envelope.accountInstance, version: version))
        var payloadBytes = bytes
        var receipt: String?
        if version == 2 {
            guard bytes.count > 64, let pin = String(data: bytes.prefix(64), encoding: .utf8),
                  pin.range(of: #"\A[a-f0-9]{64}\z"#, options: .regularExpression) != nil
            else { throw ShoppingFailure.unavailable }
            receipt = pin
            payloadBytes = bytes.dropFirst(64)
        }
        guard let payload = String(data: payloadBytes, encoding: .utf8) else { throw ShoppingFailure.unavailable }
        let value: [String: Any] = ["version": 1, "accountId": envelope.accountId,
                                    "accountInstance": envelope.accountInstance, "payload": payload]
        return (value, receipt)
    }
    func read() throws -> [String: Any] {
        var result: [String: Any] = ["generation": generation, "value": NSNull()]
        if let current = try readContents(), current.receipt == nil { result["value"] = current.value }
        return result
    }
    func hasSnapshot() -> Bool {
        FileManager.default.fileExists(atPath: file.path) && !FileManager.default.fileExists(atPath: marker.path)
    }
    func write(expected: String, value: [String: Any]?) throws {
        guard expected == generation else { throw ShoppingFailure.unavailable }
        try refusePendingWrite()
        guard let value = value else { try eraseContent(); return }
        try writeContents(value, receipt: nil)
    }
    func hasPendingUpdate() throws -> Bool {
        guard publicLane else { return false }
        return try envelope()?.version == 2
    }
    func hasRecoverableUpdate() throws -> Bool {
        try hasPendingUpdate() || held?.hasSnapshot() == true
    }
    func preparePendingFor(owner: String, instance: String, isCurrent: () -> Bool) throws -> Bool {
        guard let held else { throw ShoppingFailure.unavailable }
        let main = try recoveryCopy()
        let saved = try held.recoveryCopy()
        if let saved, saved.receipt == nil { throw ShoppingFailure.unavailable }
        if let main, main.receipt != nil {
            if let saved, saved != main { throw ShoppingFailure.unavailable }
            if !main.matches(owner: owner, instance: instance) {
                try movePending(main, to: held, previous: saved, isCurrent: isCurrent)
                return true
            }
            if saved != nil { try held.eraseRecoveryCopy(isCurrent: isCurrent) }
            return false
        }
        guard let saved, saved.matches(owner: owner, instance: instance) else { return false }
        guard main == nil else { throw ShoppingFailure.unavailable }
        try held.movePending(saved, to: self, previous: nil, isCurrent: isCurrent)
        return true
    }
    private func recoveryCopy() throws -> ShoppingRecoveryCopy? {
        guard let contents = try readContents() else { return nil }
        guard let owner = contents.value["accountId"] as? String,
              let instance = contents.value["accountInstance"] as? String,
              let payload = contents.value["payload"] as? String else { throw ShoppingFailure.unavailable }
        return ShoppingRecoveryCopy(owner: owner, instance: instance, payload: payload, receipt: contents.receipt)
    }
    private func movePending(_ copy: ShoppingRecoveryCopy, to destination: ProtectedShopping,
                             previous: ShoppingRecoveryCopy?, isCurrent: () -> Bool) throws {
        if previous == nil {
            guard isCurrent() else { throw ShoppingFailure.unavailable }
            destination.generation = UUID().uuidString.lowercased()
            try destination.writeContents(copy.value, receipt: copy.receipt)
        }
        // Verify the settled write before removing the source.
        guard try destination.recoveryCopy() == copy else { throw ShoppingFailure.unavailable }
        try eraseRecoveryCopy(isCurrent: isCurrent)
    }
    private func eraseRecoveryCopy(isCurrent: () -> Bool) throws {
        guard isCurrent() else { throw ShoppingFailure.unavailable }
        generation = UUID().uuidString.lowercased()
        try eraseContent()
        guard try recoveryCopy() == nil else { throw ShoppingFailure.unavailable }
    }
    private func refusePendingWrite() throws {
        if try hasPendingUpdate() { throw ShoppingFailure.unavailable }
    }
    private func writeContents(_ value: [String: Any], receipt: String?) throws {
        guard value["version"] as? Int == 1, let owner = value["accountId"] as? String,
              let instance = value["accountInstance"] as? String, let payload = value["payload"] as? String,
              payload.utf8.count <= 8 * 1024 * 1024 else { throw ShoppingFailure.unavailable }
        if let receipt, receipt.range(of: #"\A[a-f0-9]{64}\z"#, options: .regularExpression) == nil {
            throw ShoppingFailure.unavailable
        }
        let version = receipt == nil ? 1 : 2
        let raw = Data(((receipt ?? "") + payload).utf8)
        let sealed = try AES.GCM.seal(raw, using: key(create: true), authenticating: aad(owner, instance, version: version))
        guard let ciphertext = sealed.combined else { throw ShoppingFailure.unavailable }
        let envelope = ShoppingEnvelope(version: version, accountId: owner, accountInstance: instance, ciphertext: ciphertext)
        try JSONEncoder().encode(envelope).write(to: file, options: [.atomic, .completeFileProtection])
        if FileManager.default.fileExists(atPath: marker.path) { try FileManager.default.removeItem(at: marker) }
    }
    func clear() throws -> [String: String] {
        try refusePendingWrite()
        generation = UUID().uuidString.lowercased(); try eraseContent()
        return ["generation": generation]
    }
    func pendingReceipt(owner: String, instance: String) throws -> String? {
        guard publicLane, held?.hasSnapshot() != true,
              let current = try readContents(), current.value["accountId"] as? String == owner,
              current.value["accountInstance"] as? String == instance else { return nil }
        return current.receipt
    }
    func commitUpdate(expected: String, value: [String: Any], receipt: String) throws -> String {
        guard publicLane, expected == generation, held?.hasSnapshot() != true else { throw ShoppingFailure.unavailable }
        try refusePendingWrite()
        try writeContents(value, receipt: receipt)
        generation = UUID().uuidString.lowercased()
        return generation
    }
    func finishUpdate(owner: String, instance: String, receipt: String) throws -> String {
        guard publicLane, held?.hasSnapshot() != true, let current = try readContents(), current.receipt == receipt,
              current.value["accountId"] as? String == owner,
              current.value["accountInstance"] as? String == instance else { throw ShoppingFailure.unavailable }
        try writeContents(current.value, receipt: nil)
        generation = UUID().uuidString.lowercased()
        return generation
    }
}
