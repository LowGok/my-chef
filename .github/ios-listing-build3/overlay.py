"""Apply the listing-only driver to the exact Swift fixture in a disposable checkout."""

import hashlib
from pathlib import Path
import subprocess
import sys

SOURCE = "08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb"
PLUGIN = "mobile/ios/App/App/MyChefNativePlugin.swift"
PLUGIN_SHA = "5f08c43728c1e492e351ba09ceb4fc3954eb5908873685b88337744dfc923cf8"
FENCE = """#if targetEnvironment(simulator)
private enum ListingCaptureNetwork {
    static var active: Bool {
        ProcessInfo.processInfo.arguments.contains("--mychef-listing-fixture")
    }

    static func permits(_ url: URL) -> Bool {
        guard active else { return true }
        guard let parts = URLComponents(url: url, resolvingAgainstBaseURL: false) else { return false }
        return parts.scheme == "https" && parts.percentEncodedHost == "localhost" && parts.port == 8977 &&
            parts.user == nil && parts.password == nil && parts.fragment == nil
    }
}
#endif

"""


def replace_once(text, old, new):
    if text.count(old) != 1:
        raise SystemExit("Exact simulator fixture anchor differs.")
    return text.replace(old, new)


def instrument(raw, hook):
    if hashlib.sha256(raw).hexdigest() != PLUGIN_SHA:
        raise SystemExit("Expected the unmodified Build 3 app bridge.")
    text = raw.decode()
    text = replace_once(text, "private struct ReviewerReply: Sendable {", FENCE + "private struct ReviewerReply: Sendable {")
    anchor = "        if origin != nil { configureHTTP() }"
    text = replace_once(text, anchor, '''        #if targetEnvironment(simulator)
        if ListingCaptureNetwork.active && origin != "https://localhost:8977" { origin = nil }
        #endif
''' + anchor)
    anchor = "    @objc func readRuntime(_ call: CAPPluginCall) {"
    text = replace_once(text, anchor, '''    #if targetEnvironment(simulator)
    public override func shouldOverrideLoad(_ navigationAction: WKNavigationAction) -> NSNumber? {
        guard ListingCaptureNetwork.active else { return nil }
        guard let url = navigationAction.request.url else { return NSNumber(value: true) }
        if url.absoluteString == "about:blank" { return nil }
        guard let parts = URLComponents(url: url, resolvingAgainstBaseURL: false),
              parts.scheme == "capacitor", parts.percentEncodedHost == "localhost", parts.port == nil,
              parts.user == nil, parts.password == nil else { return NSNumber(value: true) }
        return nil
    }
    #endif

''' + anchor)
    for anchor, variable in (
        ("        guard let url = URL(string: origin + path) else { throw NativeFailure.invalid }", "url"),
        ("            guard let routed, let target = URL(string: origin + routed) else { throw NativeFailure.invalid }", "target"),
    ):
        indent = anchor[:len(anchor) - len(anchor.lstrip())]
        text = replace_once(text, anchor, anchor + "\n" + indent + "#if targetEnvironment(simulator)\n"
                            + indent + f"guard ListingCaptureNetwork.permits({variable}) else {{ throw NativeFailure.invalid }}\n"
                            + indent + "#endif")
    anchor = '        var request = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 60)\n'
    anchor += '        request.httpMethod = "GET"; request.httpShouldHandleCookies = false'
    text = replace_once(text, anchor, '''        #if targetEnvironment(simulator)
        guard ListingCaptureNetwork.permits(url) else {
            call.reject("The photo is unavailable", "native_media"); return
        }
        #endif
''' + anchor)
    for anchor, error in (
        ("    @objc func openExternal(_ call: CAPPluginCall) {", "native_media"),
        ("    @objc func openReminderSettings(_ call: CAPPluginCall) {", "native_reminder"),
    ):
        text = replace_once(text, anchor, anchor + '''
        #if targetEnvironment(simulator)
        guard !ListingCaptureNetwork.active else { call.reject("Unavailable in the listing fixture", "''' + error + '''"); return }
        #endif''')
    anchor = "                    startAppleReminderWork(call, id: requestId, origin: origin, lane: lane, bearer: String(value.dropFirst(7)))"
    text = replace_once(text, anchor, '''                    #if targetEnvironment(simulator)
                    guard !ListingCaptureNetwork.active else { throw NativeFailure.invalid }
                    #endif
''' + anchor)
    text = replace_once(text, 'ProcessInfo.processInfo.arguments.contains("--mychef-reminder-fixture")',
                        '(ProcessInfo.processInfo.arguments.contains("--mychef-reminder-fixture") || '
                        'ListingCaptureNetwork.active)')
    anchor = "        NativeRuntime.shared.receiveReminder(reference)"
    text = replace_once(text, anchor, "        if !ListingCaptureNetwork.active { NativeRuntime.shared.receiveReminder(reference) }")
    anchor = "            runReminderFixture()"
    text = replace_once(text, anchor, "            guard !ListingCaptureNetwork.active || verifyListingNetworkFence() else { return }\n" + anchor)
    anchor = "                    self.checkReminderFixtureUI(weekAndMeal, in: file.deletingLastPathComponent(), attempts: 40)"
    text = replace_once(text, anchor,
                        '                    if ListingCaptureNetwork.active {\n'
                        '                        self.checkListingFixtureUI(weekAndMeal, in: file.deletingLastPathComponent(), attempts: 240)\n'
                        '                    } else {\n' + "    " + anchor + "\n                    }")
    return replace_once(text, "    deinit { nativePlugin.shutdown() }",
                        hook + "\n    deinit { nativePlugin.shutdown() }")


def main():
    root = Path(sys.argv[1]).resolve(strict=True)
    if subprocess.check_output(["git", "rev-parse", "HEAD"], cwd=root, text=True).strip() != SOURCE:
        raise SystemExit("Wrong source checkout.")
    plugin = root / PLUGIN
    hook = Path(__file__).with_name("ListingCapture.swift.inc").read_text()
    plugin.write_text(instrument(plugin.read_bytes(), hook))


if __name__ == "__main__":
    main()
