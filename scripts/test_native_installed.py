"""Exercise the real native session bridge on disposable hosted devices."""
from contextlib import ExitStack, closing, contextmanager, nullcontext
from datetime import datetime
import base64
import hashlib
import http.client
import http.server
import json
import os
from pathlib import Path
import plistlib
import re
import shutil
import ssl
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time

from e2e_server import fixture_email, fixture_imports

ROOT = Path(__file__).resolve().parent.parent
GENERATED = ROOT / "mobile/.generated"
ARTIFACTS = GENERATED / "artifacts"
from native_identity import application_id

LANE = os.environ.get("NATIVE_IDENTITY_LANE", "preview")
APP = application_id()
PLATFORM = os.environ.get("NATIVE_PLATFORM")
ORIGIN = "https://localhost:8977"
ENV = {k: v for k, v in os.environ.items() if k in {
    "PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "ANDROID_HOME", "ANDROID_SDK_ROOT", "NATIVE_IDENTITY_LANE"
}}
ENV.update(DEVELOPER_DIR="/Applications/Xcode_26.3.app/Contents/Developer", GOTOOLCHAIN="go1.27.5", CGO_ENABLED="0")


def command(*argv, timeout=90, data=None):
    result = subprocess.run(argv, cwd=ROOT, env=ENV, input=data, text=True,
                            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=timeout)
    if result.returncode:
        raise RuntimeError(f"{Path(argv[0]).name} {argv[1]} failed: {result.stdout[-3000:]}")
    return result.stdout.strip()


def wait_for(check, description, seconds=100):
    end = time.monotonic() + seconds
    while time.monotonic() < end:
        if check():
            return
        time.sleep(1)
    raise RuntimeError(f"Timed out waiting for {description}")


def verify_stage(check, description, events, rejected_tls, diagnostics, *, launch, event_start=0, tls_start=0):
    try:
        launch()
        wait_for(check, description)
    except (RuntimeError, subprocess.SubprocessError):
        print(f"Synthetic session response statuses: {events[event_start:][-12:]}", flush=True)
        print(f"Fixture TLS rejection reasons: {sorted(set(rejected_tls[tls_start:]))}", flush=True)
        try:
            diagnostics()
        except (OSError, RuntimeError, subprocess.SubprocessError):
            print("Device diagnostics could not be collected", flush=True)
        raise


def terminate(process):
    if process.poll() is None:
        process.terminate()
        try:
            process.wait(timeout=15)
        except subprocess.TimeoutExpired:
            process.kill()
            process.wait()


def android_request_diagnostics(adb_path):
    logs = subprocess.run([adb_path, "-s", "emulator-5554", "logcat", "-d", "-s", "MyChefNativeCheck:I", "*:S"],
                          env=ENV, capture_output=True, text=True, timeout=20)
    allowed = re.compile(
        r"(?:session (?:GET|POST)|profile PUT|favorite-week GET|menus GET|generations POST) "
        r"(?:bridge|rejected|queued|io-(?:tls|connect|timeout|eof|protocol|socket|other)|response(?:-rejected)?|enqueue-failure)$"
    )
    stages = [match.group() for line in logs.stdout.splitlines() if (match := allowed.search(line))]
    print(f"Disposable Android bridge stages: {stages[-24:]}", flush=True)


class FixtureHTTPS(http.server.ThreadingHTTPServer):
    def __init__(self, address, handler, context, rejected_tls):
        self.context = context
        self.rejected_tls = rejected_tls
        self.connection_accepted = threading.Event()
        super().__init__(address, handler)

    def get_request(self):
        raw, peer = super().get_request()
        # A partial TLS or HTTP exchange must fence simulator recovery too.
        self.connection_accepted.set()
        raw.settimeout(5)
        try:
            return self.context.wrap_socket(raw, server_side=True), peer
        except ssl.SSLError as exc:
            self.rejected_tls.append(exc.reason or "unspecified")
            raw.close()
            raise
        except OSError:
            raw.close()
            raise


def fixture(state, stack, journeys=False, billing=False):
    print("Building disposable Go fixture", flush=True)
    flags = []
    if sys.platform == "darwin":
        # This fixture deliberately never runs the Linux-only import worker.
        # Refuse its listener on macOS; leave the real source and UID checks alone.
        stub = state / "worker_socket_fixture.go"
        stub.write_text('package imports\nimport "net"\n'
                        'func ListenPrivateWorker(string, uint32) (net.Listener, error) {\n'
                        'return nil, ErrExtractionUnavailable\n}\n')
        overlay = state / "go-overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(ROOT / "internal/imports/worker_socket.go"): str(stub)}}))
        flags = ["-overlay", str(overlay)]
    for binary in ("mychef", "mychef-migrate"):
        tags = ["-tags", "mychef_billing_fixture"] if billing and binary == "mychef" else []
        command("go", "build", *flags, *tags, "-trimpath", "-o", str(state / binary), "./cmd/" + binary, timeout=450)
    email, _ = fixture_email(state)
    db = str(state / "app.db")
    app_env = dict(ENV, **email, MYCHEF_ADDR="127.0.0.1:18137", MYCHEF_ORIGIN=ORIGIN,
                   MYCHEF_DB=db, MYCHEF_LIFECYCLE_DB=db + ".lifecycle", MYCHEF_DEV="1",
                   MYCHEF_PROVIDER="fixture", MYCHEF_E2E="1", MYCHEF_PUSH_FIXTURE="1", MYCHEF_FEEDBACK_TO="operator@example.test")
    if billing:
        app_env.update(MYCHEF_BILLING_FIXTURE="1", MYCHEF_BILLING_FIXTURE_ROOT=str(state))
    if LANE == "app":
        app_env.update(MYCHEF_NATIVE_APP_INGRESS="1", MYCHEF_NATIVE_IDENTITY_FIXTURE="1")
    if journeys:
        app_env.update(stack.enter_context(fixture_imports(ROOT, state, app_env)))
    subprocess.run([str(state / "mychef-migrate"), "up", "--db", db], env=app_env, check=True, timeout=60)
    if billing:
        subprocess.run([str(state / "mychef-migrate"), "premium-journal-up", "--db", db,
                        "--lifecycle-db", app_env["MYCHEF_LIFECYCLE_DB"]], env=app_env, check=True, timeout=60)
    log = stack.enter_context((state / "server.log").open("w"))
    app = subprocess.Popen([str(state / "mychef")], cwd=ROOT, env=app_env, stdout=log, stderr=log)
    stack.callback(terminate, app)

    def ready():
        if app.poll() is not None:
            messages = []
            for line in (state / "server.log").read_text(errors="replace").splitlines()[-8:]:
                try:
                    item = json.loads(line)
                except ValueError:
                    continue
                message = item.get("msg", "")
                if item.get("level") == "ERROR" and re.fullmatch(r"[A-Za-z0-9 ;,-]{1,120}", message):
                    messages.append(message)
            raise RuntimeError("Disposable app stopped during startup: " + ("; ".join(messages) or "no startup error recorded"))
        try:
            with closing(http.client.HTTPConnection("127.0.0.1", 18137, timeout=2)) as client:
                client.request("GET", "/healthz")
                return client.getresponse().status == 200
        except OSError:
            return False
    wait_for(ready, "disposable Go backend", 35)
    events = []
    rejected_tls = []
    shopping_sync = {}
    shopping_lock = threading.Lock()

    class Proxy(http.server.BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *_):
            pass  # No request headers, bodies, tokens or proofs in evidence.

        def advance_shopping_revision(self, client, headers):
            # Same disposable actor, same loopback server. Preserve the
            # original request below so its now-stale revision is rejected.
            client.request("GET", self.path, headers=headers)
            result = client.getresponse()
            body = result.read(1_048_577)
            if result.status != 200 or len(body) > 1_048_576:
                return False
            latest = json.loads(body)
            latest["items"].append({"id": "native-remote-salt", "name": "Native remote salt",
                                    "state": "buy", "manual": True, "contributions": []})
            client.request("PUT", self.path, json.dumps(latest).encode(), headers)
            saved = client.getresponse()
            return saved.status == 200 and len(saved.read(1_048_577)) <= 1_048_576

        def forward(self):
            prefix = "/api/native/app/v1/" if LANE == "app" else "/api/native/v1/"
            if not self.path.startswith(prefix) or not re.fullmatch(r"[A-Za-z0-9_/?=&%.+~-]{1,4096}", self.path[len(prefix):]):
                self.send_error(404)
                return
            logical_path = "/api/native/v1/" + self.path[len(prefix):]
            if (state / "native-network-offline").exists():
                # Loopback remains reachable through ADB with radios disabled.
                # Drop the connection so the native client sees transport loss.
                self.close_connection = True
                return
            size = int(self.headers.get("Content-Length", "0"))
            if not 0 <= size <= 24 * 1024 * 1024:
                self.send_error(413)
                return
            request_body = self.rfile.read(size)
            with closing(http.client.HTTPConnection("127.0.0.1", 18137, timeout=8)) as client:
                headers = {k: self.headers[k] for k in ("Authorization", "Content-Type", "Cookie", "Accept", "Idempotency-Key", "If-Match", "If-None-Match") if k in self.headers}
                if journeys and self.command == "PUT" and re.fullmatch(r"/api/native/v1/shopping/\d{4}-\d{2}-\d{2}", logical_path):
                    try:
                        (state / "native-shopping-conflict").unlink()
                    except FileNotFoundError:
                        pass
                    else:
                        if not self.advance_shopping_revision(client, headers):
                            self.send_error(502)
                            return
                client.request(self.command, self.path, request_body, headers)
                response = client.getresponse()
                body = response.read(32 * 1024 * 1024 + 1)
                if len(body) > 32 * 1024 * 1024:
                    self.send_error(502)
                    return
                if journeys and self.command == "POST" and logical_path == "/api/native/v1/personal-recipes" and response.status in (200, 201):
                    try:
                        (state / "native-personal-save-drop").unlink()
                    except FileNotFoundError:
                        pass
                    else:
                        # The server committed the operation. Lose only this
                        # response so the actual native client must retry it.
                        self.close_connection = True
                        return
                self.send_response(response.status)
                for name in ("Content-Type", "Content-Disposition", "ETag", "X-MyChef-User", "Retry-After"):
                    if response.getheader(name):
                        self.send_header(name, response.getheader(name))
                self.send_header("Content-Length", str(len(body)))
                if PLATFORM == "android":
                    # ADB reverse can leave an idle pooled socket stale after
                    # the fixture's bounded read timeout closes it. Announce
                    # closure while the complete response is still available.
                    self.send_header("Connection", "close")
                    self.close_connection = True
                self.end_headers()
                self.wfile.write(body)
                # Fixed route groups only: no IDs, query values or response bodies.
                route = logical_path.split("?", 1)[0].removeprefix("/api/native/v1/")
                event_kind = route if route in ("session", "refresh", "login", "profile", "menus", "generations", "personal-recipes", "feedback", "account/deletion", "planning-reminders/installation", "planning-reminders/open") else "feature"
                if re.fullmatch(r"favorite-weeks/\d{4}-\d{2}-\d{2}", route):
                    event_kind = "favorite-week"
                if billing:
                    if route in ("billing/checkouts", "billing/restore", "billing/status"):
                        event_kind = route
                    elif re.fullmatch(r"billing/checkouts/[a-f0-9-]+/(?:launch|verify)", route):
                        event_kind = "billing/" + route.rsplit("/", 1)[-1]
                events.append((self.command, event_kind, response.status))
                if journeys and self.command == "PUT" and response.status == 200 and re.fullmatch(r"/api/native/v1/shopping/\d{4}-\d{2}-\d{2}", logical_path):
                    value = json.loads(request_body)
                    names = [item.get("name") for item in value.get("items", [])]
                    with shopping_lock:
                        for name in ("Native offline coffee", "Native offline tea"):
                            if names.count(name) == 1:
                                shopping_sync[name] = self.path
                        both = len(shopping_sync) == 2 and len(set(shopping_sync.values())) == 2
                        (state / "native-shopping-synced.json").write_text(json.dumps({"bothWeeks": both}, separators=(",", ":")))
        do_POST = do_GET = do_PUT = do_PATCH = do_DELETE = forward

    ca, key, cert = (str(state / name) for name in ("ca.pem", "leaf.key", "leaf.pem"))
    ca_key, csr = str(state / "ca.key"), str(state / "leaf.csr")
    ca_config = state / "ca.cnf"
    ca_config.write_text("[req]\ndistinguished_name=dn\nx509_extensions=root\n[dn]\n"
                         "[root]\nbasicConstraints=critical,CA:TRUE\n"
                         "keyUsage=critical,keyCertSign,cRLSign\nsubjectKeyIdentifier=hash\n")
    command("openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", ca_key, "-out", ca,
            "-days", "1", "-sha256", "-config", str(ca_config), "-subj", "/CN=MyChef disposable device fixture")
    command("openssl", "req", "-newkey", "rsa:2048", "-nodes", "-keyout", key, "-out", csr, "-subj", "/CN=localhost")
    ext = state / "leaf.ext"
    ext.write_text("basicConstraints=critical,CA:FALSE\nkeyUsage=critical,digitalSignature,keyEncipherment\n"
                   "extendedKeyUsage=serverAuth\nauthorityKeyIdentifier=keyid\nsubjectKeyIdentifier=hash\n"
                   "subjectAltName=DNS:localhost,IP:127.0.0.1\n")
    command("openssl", "x509", "-req", "-in", csr, "-CA", ca, "-CAkey", ca_key, "-CAcreateserial", "-out", cert,
            "-days", "1", "-sha256", "-extfile", str(ext))
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(cert, key)

    server = FixtureHTTPS(("127.0.0.1", 8977), Proxy, context, rejected_tls)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    stack.callback(server.server_close)
    stack.callback(server.shutdown)
    return ca, events, rejected_tls, server.connection_accepted


def android(state, stack, ca, apk):
    from native_android_probe import SYSTEM_UI_ANR, dismiss_system_ui_anr, focused_window

    print("Booting Android API 33 emulator", flush=True)
    sdk = Path(ENV["ANDROID_HOME"])
    manager = str(sdk / "cmdline-tools/latest/bin/sdkmanager")
    avdmanager = str(sdk / "cmdline-tools/latest/bin/avdmanager")
    image = "system-images;android-33;google_apis;x86_64"
    subprocess.run(["sudo", "chmod", "0666", "/dev/kvm"], check=True, timeout=20)
    # The hosted image includes several large NDKs. The Java-only APK is
    # already built, and neither its emulator nor apksigner uses an NDK.
    print(f"Android fixture disk before cleanup: {shutil.disk_usage(sdk).free // 1024**2} MiB", flush=True)
    installed = command(manager, "--list_installed", timeout=90)
    ndks = re.findall(r"^\s*(ndk;[0-9.]+)\s*\|", installed, flags=re.MULTILINE)
    if ndks:
        command(manager, "--uninstall", *ndks, timeout=180)
    print(f"Android fixture disk after cleanup: {shutil.disk_usage(sdk).free // 1024**2} MiB", flush=True)
    command(manager, "--install", image, timeout=240)
    command(avdmanager, "create", "avd", "--name", "mychef-ci", "--package", image, data="no\n")
    adb_path = str(sdk / "platform-tools/adb")
    emu_path = str(sdk / "emulator/emulator")
    print(command(emu_path, "-accel-check"), flush=True)
    boot_log = state / "emulator.log"
    boot_output = stack.enter_context(boot_log.open("w"))
    subprocess.run([adb_path, "start-server"], env=ENV, check=True, timeout=25,
                   stdout=boot_output, stderr=boot_output)
    emulator = subprocess.Popen([emu_path, "-avd", "mychef-ci", "-port", "5554", "-no-window", "-no-audio",
                                "-no-snapshot", "-writable-system", "-gpu", "software", "-no-boot-anim",
                                "-camera-back", "none", "-memory", "2048", "-partition-size", "2048"], env=ENV,
                                stdout=boot_output, stderr=boot_output)
    stack.callback(terminate, emulator)
    adb = lambda *args: command(adb_path, "-s", "emulator-5554", *args)

    def attached():
        if emulator.poll() is not None:
            raise RuntimeError("Emulator process exited before attaching")
        return "emulator-5554\tdevice" in command(adb_path, "devices")

    try:
        wait_for(attached, "Android ADB transport", 180)
        wait_for(lambda: adb("shell", "getprop", "sys.boot_completed") == "1", "Android boot", 150)
    except RuntimeError:
        print(boot_log.read_text(errors="replace")[-5000:].replace(str(ROOT), "[workspace]"), flush=True)
        raise
    print("Android booted; installing the fixture CA", flush=True)
    adb("root")
    adb("wait-for-device")
    remount = adb("remount")
    if "remount succeeded" not in remount.lower():
        adb("disable-verity")
        adb("reboot")
        adb("wait-for-device")
        wait_for(lambda: adb("shell", "getprop", "sys.boot_completed") == "1", "Android remount reboot", 120)
        adb("root")
        adb("wait-for-device")
        adb("remount")
    fingerprint = command("openssl", "x509", "-in", ca, "-subject_hash_old", "-noout")
    if not re.fullmatch(r"[a-f0-9]{8}", fingerprint):
        raise RuntimeError("Unexpected fixture CA name")
    target = f"/system/etc/security/cacerts/{fingerprint}.0"
    adb("push", ca, target)
    adb("shell", "chmod", "644", target)
    adb("shell", "restorecon", target)
    adb("reverse", "tcp:8977", "tcp:8977")
    adb("install", str(apk))
    # Instrumentation sends real input, so a background WebView is insufficient.
    # Keep this disposable emulator's screen on for the bounded 25-minute job.
    adb("shell", "settings", "put", "system", "screen_off_timeout", "1800000")
    if adb("shell", "settings", "get", "system", "screen_off_timeout") != "1800000":
        raise RuntimeError("Disposable Android display timeout was not applied")
    version = adb("shell", "getprop", "ro.build.version.sdk")
    webview = next((x.strip() for x in adb("shell", "dumpsys", "webviewupdate").splitlines() if "Current WebView package" in x), "unreported")
    signature = command(str(sdk / "build-tools/36.0.0/apksigner"), "verify", "--print-certs", str(apk))
    metadata = {"api": version, "systemImage": image, "webView": webview,
                "signing": next(line for line in signature.splitlines() if "certificate SHA-256 digest:" in line)}
    system_ui_recovered = False

    def launch():
        adb("shell", "input", "keyevent", "KEYCODE_WAKEUP")
        adb("shell", "wm", "dismiss-keyguard")
        adb("shell", "am", "start", "-W", "-n", APP + "/com.gkldevelopment.mychef.preview.MainActivity")

        def focused():
            nonlocal system_ui_recovered
            window = focused_window(adb)
            if window == SYSTEM_UI_ANR and not system_ui_recovered and dismiss_system_ui_anr(adb):
                system_ui_recovered = True
                metadata["systemUiRecovered"] = True
                print("Closed one unresponsive System UI dialog on the disposable emulator", flush=True)
            return window.startswith(APP + "/") and not window.endswith(" EXITING")

        wait_for(focused, "MyChef Android window focus", 40)

    stop = lambda: adb("shell", "am", "force-stop", APP)

    def diagnostics():
        result = subprocess.run([adb_path, "-s", "emulator-5554", "exec-out", "screencap", "-p"],
                                env=ENV, capture_output=True, timeout=20)
        if result.returncode == 0 and result.stdout.startswith(b"\x89PNG\r\n\x1a\n"):
            (ARTIFACTS / "anonymous-launch.png").write_bytes(result.stdout)
        android_request_diagnostics(adb_path)

    return metadata, launch, stop, diagnostics


def launch_ios_initial(launch, reboot, has_fixture_activity):
    try:
        return launch()
    except subprocess.TimeoutExpired:
        if has_fixture_activity():
            raise
        print("Initial simctl launch timed out before fixture traffic; rebooting the disposable simulator once.", flush=True)
        reboot()
        if has_fixture_activity():
            raise
        return launch()


def ios(state, stack, ca, package, reminder_inputs=None, *, has_fixture_activity, billing=False):
    # Verify the archive before booting the simulator. The host Mach-O tools
    # do not need CoreSimulator, and can otherwise contend with its first boot.
    command("/usr/bin/ditto", "-x", "-k", str(package), str(state))
    app = state / "App.app"
    info = plistlib.loads((app / "Info.plist").read_bytes())
    if info.get("CFBundleIdentifier") != APP or info.get("CFBundleSupportedPlatforms") != ["iPhoneSimulator"]:
        raise RuntimeError("Unexpected simulator app identity")
    if (app / "public/app/mychef-ios-billing-fixture.js").is_file() != billing:
        raise RuntimeError("Unexpected simulator billing fixture asset")
    access_group = "MYCHEF0000." + APP
    binary = app / "App"
    sections = command("otool", "-l", str(binary))
    expected = (GENERATED / "simulator-keychain.plist").read_bytes()
    if (not re.search(r"sectname __entitlements\s+segname __TEXT\b", sections) or expected not in binary.read_bytes()
            or plistlib.loads(expected) != {"application-identifier": access_group, "keychain-access-groups": [access_group]}):
        raise RuntimeError("Unexpected simulator Keychain identity")
    print("Verified the linked simulator Keychain identity", flush=True)

    simctl = Path(command("xcrun", "--find", "simctl", timeout=30)).resolve()
    if not simctl.is_relative_to(Path(ENV["DEVELOPER_DIR"]).resolve()) or not simctl.is_file():
        raise RuntimeError("Could not resolve the selected Xcode simulator tool")
    print("Booting iPhone simulator", flush=True)
    def sim(*args, timeout=150):
        return command(str(simctl), *args, timeout=timeout)

    runtimes = json.loads(sim("list", "devices", "available", "-j"))["devices"]
    runtime, device = next((runtime, device) for runtime, devices in runtimes.items()
                           if runtime.endswith("iOS-18-6") for device in devices if device["name"] == "iPhone 16")
    identifier = sim("create", "MyChef fixture", device["deviceTypeIdentifier"], runtime)
    if not re.fullmatch(r"[0-9A-Fa-f]{8}(?:-[0-9A-Fa-f]{4}){3}-[0-9A-Fa-f]{12}", identifier):
        raise RuntimeError("CoreSimulator did not return a device identifier")

    def cleanup():
        for operation in ("shutdown", "delete"):
            try:
                subprocess.run([str(simctl), operation, identifier], env=ENV,
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
            except subprocess.TimeoutExpired:
                print("Disposable simulator cleanup timed out: " + operation, flush=True)

    stack.callback(cleanup)

    def boot():
        sim("boot", identifier)
        try:
            sim("bootstatus", identifier, timeout=240)
        except subprocess.TimeoutExpired as error:
            output = error.stdout or b""
            if isinstance(output, bytes):
                output = output.decode(errors="replace")
            phases = re.findall(r"\bStatus=(\d{1,3}),\s*isTerminal=(?:YES|NO)", output)
            devices = json.loads(sim("list", "devices", "booted", "-j", timeout=30))["devices"]
            if not any(entry.get("udid") == identifier and entry.get("state") == "Booted"
                       for entry in devices.get(runtime, [])):
                print("iPhone simulator did not boot. CoreSimulator status: "
                      + (phases[-1] if phases else "unreported"), flush=True)
                raise
            # bootstatus also waits for simulator setup tasks. Check the exact
            # booted device directly; trust, installation and launch still must pass.
            sim("spawn", identifier, "launchctl", "print", "system", timeout=30)
            print("CoreSimulator reports Booted; continuing with the installed app check", flush=True)

    def reboot():
        sim("shutdown", identifier, timeout=60)
        boot()
        sim("get_app_container", identifier, APP, "data", timeout=30)

    boot()
    sim("keychain", identifier, "add-root-cert", ca)
    sim("install", identifier, str(app))
    print("Installed the verified simulator package", flush=True)

    def diagnostics():
        # Only this fresh simulator and its anonymous fixture are visible.
        try:
            sim("io", identifier, "screenshot", str(ARTIFACTS / "anonymous-launch.png"), timeout=20)
        except (RuntimeError, subprocess.SubprocessError):
            print("Simulator screenshot unavailable", flush=True)
        output = subprocess.run([str(simctl), "spawn", identifier, "log", "show", "--last", "5m",
                                 "--style", "compact", "--predicate",
                                 'process == "App" AND (subsystem == "com.apple.CFNetwork" OR subsystem == "com.apple.WebKit")'],
                                env=ENV, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, timeout=25).stdout
        # Never emit raw OS logs, which can include headers or unrelated paths.
        codes = sorted(set(re.findall(r"(?:NSURLErrorDomain Code=|error\s+)(-\d{2,6})\b", output)))
        print("Simulator network error codes: " + (", ".join(codes) or "none recorded"), flush=True)

    launches = 0
    reminder_result = None
    def launch():
        nonlocal launches, reminder_result
        launches += 1
        if launches == 1 and LANE == "app":
            return launch_ios_initial(lambda: sim("launch", identifier, APP), reboot, has_fixture_activity)
        if launches != 2 or reminder_inputs is None:
            return sim("launch", identifier, APP)
        # The app must read the simulator's real OS setting on its cold launch.
        sim("ui", identifier, "content_size", "accessibility-medium")
        container = Path(sim("get_app_container", identifier, APP, "data"))
        temporary = container / "tmp"
        if not temporary.is_dir() or not temporary.resolve().is_relative_to(container.resolve()):
            raise RuntimeError("Unexpected disposable simulator container")
        reminder_result = temporary / "mychef-reminder-result.json"
        reminder_result.unlink(missing_ok=True)
        (temporary / "mychef-reminder-fixture.json").write_text(json.dumps(reminder_inputs))
        return sim("launch", identifier, APP, "--mychef-reminder-fixture")

    def reminder_ui_passed():
        return reminder_result is not None and ios_reminder_ui_passed(reminder_result)

    def start_billing(inputs):
        if not billing:
            raise RuntimeError("Simulator billing fixtures are not enabled")
        container = Path(sim("get_app_container", identifier, APP, "data")).resolve()
        if identifier not in container.parts or not (container / "tmp").is_dir():
            raise RuntimeError("Disposable simulator data container could not be verified")
        scratch = container / "tmp"
        result = scratch / "mychef-ios-billing-result.json"
        result.unlink(missing_ok=True)
        (scratch / "mychef-ios-billing-stage.txt").unlink(missing_ok=True)
        sim("ui", identifier, "content_size", "accessibility-medium")
        with (scratch / "mychef-ios-billing-input.json").open("x") as file:
            json.dump(inputs, file)
        sim("launch", identifier, APP, "--mychef-billing-fixture")
        return result

    return ({"runtime": runtime, "model": device["name"], "hostArchitecture": os.uname().machine,
             "signing": "simulator linker entitlements only", "keychainIdentity": access_group},
            launch, lambda: sim("terminate", identifier, APP), diagnostics, reminder_ui_passed, start_billing)


def ios_reminder_ui_passed(path):
    try:
        value = json.loads(path.read_text())
    except (OSError, ValueError):
        return False
    required = {"weekAndMeal", "scaledControls", "systemTextSize"}
    return isinstance(value, dict) and value.keys() == required and all(value[key] is True for key in required)


def ios_reminder_inputs(state):
    from datetime import datetime, timezone, timedelta
    from native_fixture_account import seed
    import secrets

    capability = json.loads((state / "fixture-inbox.json").read_text())["capability"]
    account = seed(18137, ORIGIN, capability, "nativeiosreminder")
    now = datetime.now(timezone.utc)
    monday = now.date() - timedelta(days=now.weekday())
    target = monday.isoformat()
    meal_date = (monday + timedelta(days=2)).isoformat()
    meal_title = "Simulator garden pasta"
    occurrence, reference, family = (secrets.token_hex(16) for _ in range(3))
    # The synthetic dispatch is already marked accepted. The simulator must
    # still use the real signed-in open route; no provider is called.
    with closing(sqlite3.connect(state / "app.db", timeout=10)) as db, db:
        owner, = db.execute("SELECT a.incarnation FROM account_incarnations a JOIN users u ON u.user_id=a.user_id WHERE u.email=?",
                            (account["email"],)).fetchone()
        db.execute("INSERT INTO reminder_preferences(incarnation,zone,current_enabled,advance_enabled,advance_day,advance_minute,revision,next_evaluation) "
                   "VALUES(?, 'UTC', 1, 0, 0, 0, 1, ?)", (owner, int(now.timestamp()) + 86400))
        db.execute("INSERT INTO reminder_occurrences(id,incarnation,purpose,target_week,scheduled,deadline,revision,frozen) "
                   "VALUES(?, ?, 'current', ?, ?, ?, 1, 1)",
                   (occurrence, owner, target, int(now.timestamp()) - 1, int(now.timestamp()) + 1200))
        db.execute("INSERT INTO reminder_dispatches(reference,occurrence,family_id,state,next_attempt,attempts) VALUES(?, ?, ?, 'accepted', ?, 1)",
                   (reference, occurrence, family, int(now.timestamp())))
        db.execute("INSERT INTO meals(creator_id,creationdate,recipetitle) "
                   "SELECT user_id,?,? FROM account_incarnations WHERE incarnation=?",
                   (meal_date, meal_title, owner))
    return dict(account, reference=reference, target=target, mealTitle=meal_title)


def ios_billing_verified(result, events):
    return (isinstance(result, dict)
            and set(result) == {"terms", "systemTextSize", "checkout", "restore"}
            and all(value is True for value in result.values())
            and [event for event in events if event[0] == "POST" and event[1].startswith("billing/")] == [
                ("POST", "billing/checkouts", 201), ("POST", "billing/launch", 204),
                ("POST", "billing/verify", 200), ("POST", "billing/restore", 200)])


def ios_billing_timeout(stage_path, events):
    stages = {"waiting-for-webview", "waiting-for-system-text", "waiting-for-sign-in", "fixture-input",
              "web-script", "web-error", "web-result",
              "sign-in-form", "fake-store", "sign-in", "terms", "system-text", "checkout", "restore"}
    routes = {"session", "refresh", "login", "billing/status", "billing/checkouts",
              "billing/launch", "billing/verify", "billing/restore"}
    try:
        with stage_path.open("rb") as file:
            stage = file.read(65).decode("ascii")
    except (OSError, UnicodeError):
        stage = ""
    return (stage if stage in stages or re.fullmatch(r"webkit-[1-9][0-9]?", stage) else "unreported",
            [entry for entry in events if entry[0] in {"GET", "POST"} and entry[1] in routes
             and type(entry[2]) is int and 100 <= entry[2] <= 599][-20:])


def ios_billing_journey(state, receipt, metadata, events, stop, start):
    from native_fixture_account import fixture_billing_key, seed

    lease = json.loads((state / "fixture-inbox.json").read_text())
    account = seed(18137, ORIGIN, lease["capability"], "nativeiosbilling", premium=False)
    key = fixture_billing_key(lease["capability"], "apple")
    stop()
    first = len(events)
    result = start({
        **account,
        "proofKey": base64.urlsafe_b64encode(key).rstrip(b"=").decode(),
        "expiresAt": int(datetime.fromisoformat(lease["expires"]).timestamp() * 1000),
    })
    try:
        wait_for(result.is_file, "iOS simulator subscription journey", seconds=125)
    except RuntimeError:
        stage, statuses = ios_billing_timeout(result.with_name("mychef-ios-billing-stage.txt"), events[first:])
        print(f"Disposable iOS billing stage: {stage}; route statuses: {statuses}", flush=True)
        raise
    if result.stat().st_size > 256 or not ios_billing_verified(json.loads(result.read_text()), events[first:]):
        raise RuntimeError("Unexpected iOS simulator billing result")
    checks = ["iOS system large text and focusable subscription controls",
              "verified simulated Apple purchase", "simulated Apple restore"]
    output = dict(source=receipt["candidate"], artifactSha256=receipt["artifactSha256"], device=metadata,
                  groups={"billing": checks}, passed=checks,
                  limitations="Installed iOS simulator WebView with simulated store responses; no TestFlight, real StoreKit purchase or VoiceOver.")
    (ARTIFACTS / "installed-journeys.json").write_text(json.dumps(output, indent=2) + "\n")


@contextmanager
def android_large_text(adb):
    """Use the disposable emulator's OS setting and restore it on every exit."""
    previous = adb("shell", "settings", "get", "system", "font_scale")
    if not re.fullmatch(r"(?:null|[0-9]{1,2}(?:\.[0-9]+)?)", previous):
        raise RuntimeError("Android system font setting could not be read")
    try:
        adb("shell", "settings", "put", "system", "font_scale", "1.5")
        if adb("shell", "settings", "get", "system", "font_scale") != "1.5":
            raise RuntimeError("Android system font setting did not apply")
        yield
    finally:
        if previous == "null":
            adb("shell", "settings", "delete", "system", "font_scale")
        else:
            adb("shell", "settings", "put", "system", "font_scale", previous)


def android_journeys(state, receipt, metadata, events, reminders=False, billing=False):
    from native_android_probe import build
    from native_fixture_account import seed

    capability = json.loads((state / "fixture-inbox.json").read_text())["capability"]
    sdk = Path(ENV["ANDROID_HOME"])
    apk = build(state, sdk, command)
    adb_path = str(sdk / "platform-tools/adb")
    command(adb_path, "-s", "emulator-5554", "install", str(apk))
    # Preserve actual hosted identity; never manufacture a GitHub event/context.
    for name in ("GITHUB_ACTIONS", "GITHUB_REPOSITORY", "NATIVE_PLATFORM"):
        if name in os.environ:
            ENV[name] = os.environ[name]
    def diagnose(group):
        print("Disposable native route statuses: " + str(events[-20:]), flush=True)
        try:
            android_request_diagnostics(adb_path)
        except (OSError, RuntimeError, subprocess.SubprocessError):
            print("Disposable Android bridge stages unavailable", flush=True)
        probe = max(state.glob(f"probe-{group}-[0-9][0-9][0-9]-private.log"), default=None)
        if probe is not None and probe.is_file():
            safe = [line for line in probe.read_text(errors="replace").splitlines()
                    if re.fullmatch(r"INSTRUMENTATION_(?:STATUS|RESULT): (?:pickerWindow=(?:documents|no-root|app|android-system|photos|other|no-focus)|probe=(?:ready|failed)|probeReason=(?:launch|webview|pinch-disabled|probe-timeout|instrumentation|native-control|native-window-(?:unfocused|bounds)|control-timeout|input-denied|picker-(?:window|target|activation|confirmation|return)|accessibility-controls))|INSTRUMENTATION_CODE: -?[0-9]+", line)]
            print("Disposable probe status: " + "; ".join(safe[-8:]), flush=True)

    if billing:
        groups = (("billing", 2),)
    elif reminders:
        groups = (("reminders", 2), ("reminder-text", 1))
    else:
        groups = (("core", 7), ("media", 5), ("pages", 1), ("account", 4))
    passed = {}
    failed = []
    adb = lambda *args: command(adb_path, "-s", "emulator-5554", *args)
    for group, count in groups:
        print("Starting installed Android group: " + group, flush=True)
        try:
            if group not in ("core", "reminders"):
                for marker in ("native-network-offline", "native-shopping-conflict", "native-personal-save-drop"):
                    (state / marker).unlink(missing_ok=True)
                adb("shell", "svc", "wifi", "enable")
                adb("shell", "svc", "data", "enable")
                adb("shell", "am", "force-stop", APP)
                if adb("shell", "pm", "clear", APP) != "Success":
                    raise RuntimeError("Disposable Android app state could not be cleared")
            account = (seed(18137, ORIGIN, capability, "nativeandroidbilling", premium=False) if billing
                       else seed(18137, ORIGIN, capability, "nativeandroid" + group.replace("-", "")))
            (state / "native-android-account.json").write_text(json.dumps(account))
            before = len(events)
            with android_large_text(adb) if group in ("reminder-text", "billing") else nullcontext():
                output = command("bun", "scripts/native-android-journeys.ts", str(state), group, timeout=270)
            if billing and [event for event in events[before:] if event[0] == "POST" and event[1].startswith("billing/")] != [
                    ("POST", "billing/checkouts", 201), ("POST", "billing/launch", 204), ("POST", "billing/restore", 200)]:
                raise RuntimeError("Unexpected installed Play billing sequence")
            print(output, flush=True)
            if group == "reminders":
                registration = [event for event in events[before:] if event[1] == "planning-reminders/installation"]
                if any(event[1] == "planning-reminders/installation" for event in events[:before]) or registration != [
                    ("DELETE", "planning-reminders/installation", 204), ("PUT", "planning-reminders/installation", 204),
                    ("DELETE", "planning-reminders/installation", 204),
                ]:
                    raise RuntimeError("Unexpected installed reminder registration sequence")
            if group == "reminder-text" and any(event[1] == "planning-reminders/installation" for event in events[before:]):
                raise RuntimeError("Reminder text verification attempted device registration")
            if group == "account" and ("POST", "account/deletion", 200) not in events[before:]:
                raise RuntimeError("Installed account removal did not receive a successful backend response")
            result = json.loads((state / f"native-android-journeys-{group}.json").read_text())
            checks = result.get("passed") if isinstance(result, dict) else None
            if (not isinstance(result, dict) or result.get("group") != group
                    or not isinstance(checks, list) or len(checks) != count
                    or not all(isinstance(check, str) and re.fullmatch(r"[A-Za-z0-9 /-]{1,100}", check) for check in checks)
                    or len(set(checks)) != count
                    or (group == "reminder-text" and checks != ["Android system large text and reminder accessibility nodes"])):
                raise RuntimeError("Installed Android group receipt is incomplete")
            passed[group] = checks
        except (OSError, ValueError, RuntimeError, subprocess.SubprocessError) as error:
            failed.append(group)
            if isinstance(error, RuntimeError):
                print(str(error), flush=True)
            print("Installed Android group failed: " + group, flush=True)
            diagnose(group)
    if failed:
        raise RuntimeError("Installed Android groups failed: " + ", ".join(failed))
    if reminders:
        passed["reminders"].extend(passed.pop("reminder-text"))
    result = dict(source=receipt["candidate"], artifactSha256=receipt["artifactSha256"], device=metadata,
                  groups=passed, passed=[name for names in passed.values() for name in names],
                  limitations=("Simulated store responses in the installed API 33 WebView; no licensed Play purchase or TalkBack."
                               if billing else "Disposable API 33 emulator; no physical Android device or audible TalkBack validation."))
    (ARTIFACTS / "installed-journeys.json").write_text(json.dumps(result, indent=2) + "\n")


def subscription_authorized(event, approved_pr, platform, source):
    if platform not in ("android", "ios-simulator") or not re.fullmatch(r"[1-9][0-9]*", approved_pr):
        return False
    if not isinstance(source, str) or not re.fullmatch(r"[a-f0-9]{40}", source):
        return False
    repo = event.get("repository", {})
    pr = event.get("pull_request", {})
    head = pr.get("head", {})
    head_repo = head.get("repo", {})
    return (
        event.get("action") == "labeled"
        and event.get("label", {}).get("name") == "native-subscription-fixture"
        and str(event.get("number")) == str(pr.get("number")) == approved_pr
        and event.get("sender", {}).get("login") == "LowGok"
        and repo.get("private") is False
        and repo.get("id") == head_repo.get("id") == 1454481532
        and repo.get("full_name") == head_repo.get("full_name") == "LowGok/my-chef"
        and pr.get("base", {}).get("ref") == "main"
        and head.get("ref") == "feat/subscription-billing" and head.get("sha") == source
    )


def verify_identity_receipt(receipt, platform, lane):
    expected = {"preview": "com.gkldevelopment.mychef.preview", "app": "dev.mychef.app"}.get(lane)
    candidate = receipt.get("candidate", {})
    if (not expected or receipt.get("platform") != platform or receipt.get("compilation") != "passed"
            or candidate.get("identityLane") != lane or candidate.get("appId") != expected
            or receipt.get("packagedAppId") != expected):
        raise ValueError("Installed verification package identity did not match its selected lane")


def main():
    os.umask(0o077)
    if os.environ.get("GITHUB_ACTIONS") != "true" or os.environ.get("GITHUB_REPOSITORY") != "LowGok/my-chef" or PLATFORM not in ("android", "ios-simulator"):
        raise SystemExit("This check requires the public hosted native verification workflow.")
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_text())
    receipt = json.loads((ARTIFACTS / "compilation.json").read_text())
    verify_identity_receipt(receipt, PLATFORM, LANE)
    label = event.get("label", {}).get("name")
    subscription = label == "native-subscription-fixture"
    reminders = label == "native-reminder-fixture"
    android_only_identity = label == "native-identity-installed-android"
    if android_only_identity and PLATFORM != "android":
        raise SystemExit("Android identity verification requires an Android fixture")
    identity = label == "native-identity-installed" or android_only_identity
    if identity and (event.get("repository", {}).get("private") is not False
                     or event.get("repository", {}).get("id") != 1454481532
                     or event["pull_request"]["head"].get("ref") != "feat/native-app-identity"
                     or event["pull_request"]["head"].get("repo", {}).get("id") != 1454481532
                     or event["pull_request"].get("base", {}).get("ref") != "main"
                     or str(event.get("number")) != os.environ.get("NATIVE_IDENTITY_PR")):
        raise SystemExit("Identity installed verification requires its approved public PR")
    if not identity and LANE != "preview":
        raise SystemExit("Legacy installed verification is Preview only")
    if subscription and (os.environ.get("GITHUB_EVENT_NAME") != "pull_request"
                         or not subscription_authorized(event, os.environ.get("NATIVE_SUBSCRIPTION_PR", ""),
                                                        PLATFORM, receipt["candidate"]["sourceCommit"])
                         or command("git", "rev-parse", "HEAD") != receipt["candidate"]["sourceCommit"]):
        raise SystemExit("Subscription installed verification requires its exact approved public PR")
    expected_package = "mychef-compile.apk" if PLATFORM == "android" else "mychef-compile-simulator.app.zip"
    package = ARTIFACTS / expected_package
    if (label not in ("native-installed", f"native-installed-{PLATFORM}", "native-reminder-fixture",
                      "native-identity-installed", "native-identity-installed-android", "native-subscription-fixture")
            or (reminders and (event["pull_request"]["head"].get("ref") != "feat/weekly-reminders"
                              or str(event.get("number")) != os.environ.get("NATIVE_REMINDER_PR")))
            or event.get("sender", {}).get("login") != "LowGok"
            or receipt["platform"] != PLATFORM
            or receipt["candidate"]["sourceCommit"] != event["pull_request"]["head"]["sha"]
            or receipt["artifact"] != expected_package
            or hashlib.sha256(package.read_bytes()).hexdigest() != receipt["artifactSha256"]):
        raise SystemExit("Installed verification source or artifact did not match the authorized run.")
    journeys = not subscription and PLATFORM == "android" and os.environ.get("NATIVE_ANDROID_JOURNEYS") == "1"
    with tempfile.TemporaryDirectory(prefix="mychef-installed-") as directory, ExitStack() as stack:
        state = Path(directory).resolve()
        ca, events, rejected_tls, connection_accepted = fixture(state, stack, journeys=journeys and not reminders, billing=subscription)
        if PLATFORM == "android":
            metadata, launch, stop, diagnostics = android(state, stack, ca, package)
        else:
            metadata, launch, stop, diagnostics, reminder_ui_passed, ios_billing = ios(
                state, stack, ca, package, ios_reminder_inputs(state) if reminders else None,
                has_fixture_activity=connection_accepted.is_set, billing=subscription)
        verify_stage(lambda: ("POST", "session", 201) in events and ("GET", "session", 200) in events,
                     "native HTTPS session", events, rejected_tls, diagnostics, launch=launch)
        print("Installed app opened a native HTTPS session", flush=True)
        stop()
        before = len(events)
        tls_before = len(rejected_tls)
        verify_stage(lambda: ("POST", "refresh", 200) in events[before:] and ("GET", "session", 200) in events[before:],
                     "refresh after process relaunch", events, rejected_tls, diagnostics,
                     launch=launch, event_start=before, tls_start=tls_before)
        print("Relaunch refreshed the native session from platform storage", flush=True)
        if reminders and any(event[1] == "planning-reminders/installation" for event in events):
            raise RuntimeError("Signed-out install or relaunch attempted reminder registration")
        result = dict(platform=PLATFORM, source=receipt["candidate"], artifactSha256=receipt["artifactSha256"],
                      device=metadata, passed=["install and launch", "native session over verified HTTPS", "refresh after process relaunch"],
                      limitations="Anonymous session smoke only; signed-in journeys, accessibility and iPhone TestFlight not exercised.")
        (ARTIFACTS / "installed-smoke.json").write_text(json.dumps(result, indent=2) + "\n")
        if reminders and PLATFORM == "ios-simulator":
            wait_for(lambda: ("POST", "planning-reminders/open", 200) in events[before:],
                     "owner-bound reminder open after simulator sign-in", 65)
            if ("POST", "login", 200) not in events[before:] or any(event[:2] == ("POST", "generations") for event in events[before:]):
                raise RuntimeError("Simulator did not open the reminder through sign-in without planning")
            wait_for(reminder_ui_passed, "target week meal and scaled reminder controls in iOS WebView", 45)
            result.update(passed=result["passed"] + [
                "signed-out cold reminder handoff and open after login",
                "target week and saved meal rendered after reminder open",
                "reminder labels and controls scale at 200 percent in iOS WebView",
                "reminder controls fit at the simulator OS accessibility text size",
            ], limitations="Synthetic tap and simulator text scaling; no production APNs, physical lock-screen or VoiceOver verification.")
            (ARTIFACTS / "installed-journeys.json").write_text(json.dumps(result, indent=2) + "\n")
        if subscription and PLATFORM == "android":
            android_journeys(state, receipt, metadata, events, billing=True)
        elif subscription:
            ios_billing_journey(state, receipt, metadata, events, stop, ios_billing)
        elif journeys:
            android_journeys(state, receipt, metadata, events, reminders)


if __name__ == "__main__":
    main()
