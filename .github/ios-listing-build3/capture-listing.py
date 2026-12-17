"""Capture the genuine iOS app in a disposable iPhone simulator from one exact build."""

from contextlib import ExitStack, closing
from datetime import date, timedelta
import hashlib
from html.parser import HTMLParser
import json
import os
from pathlib import Path
import plistlib
import re
import sqlite3
import struct
import subprocess
import sys
import tempfile
import time

from framebuffer import has_visible_content

DEVICES = {
    "iphone": {
        "iPhone 16 Pro": (1206, 2622),
    },
    "ipad": {
        "iPad Pro 13-inch (M4)": (2064, 2752),
        "iPad Pro (12.9-inch) (6th generation)": (2048, 2732),
        "iPad Air 13-inch (M3)": (2048, 2732),
    },
}
RUNTIME = "com.apple.CoreSimulator.SimRuntime.iOS-18-6"
SOURCE = "08c9c11b2720f913b0a4ecd9a7784680d2b2b5eb"
CSP = (
    "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' blob: data:; "
    "font-src 'self'; connect-src 'none'; object-src 'none'; frame-src 'none'; base-uri 'none'; form-action 'none'"
)


class FixtureHTML(HTMLParser):
    def __init__(self):
        super().__init__()
        self.policies = []

    def handle_starttag(self, tag, attrs):
        if tag != "meta":
            return
        values = dict(attrs)
        if (values.get("http-equiv") or "").lower() == "content-security-policy":
            self.policies.append(values.get("content"))


def verify_web_boundary(app):
    config = json.loads((app / "capacitor.config.json").read_bytes())
    if config.get("server") != {
        "hostname": "localhost", "androidScheme": "https", "iosScheme": "capacitor", "allowNavigation": [],
    } or config.get("plugins") != {"MyChefNative": {"apiOrigin": "https://localhost:8977", "identityLane": "app"}}:
        raise SystemExit("Packaged Capacitor configuration differs from the loopback fixture.")
    for path in ("index.html", "app/index.html"):
        page = FixtureHTML()
        page.feed((app / "public" / path).read_text(encoding="utf-8"))
        if page.policies != [CSP]:
            raise SystemExit("Packaged WebView CSP differs from the accepted loopback fixture.")


def run_identity():
    event = json.loads(Path(os.environ["GITHUB_EVENT_PATH"]).read_bytes())
    pull = event["pull_request"]
    number = int(pull["number"])
    refs = dict(toolingHead=pull["head"]["sha"], baseHead=pull["base"]["sha"], mergeSha=os.environ["GITHUB_SHA"])
    run = os.environ["GITHUB_RUN_ID"]
    if not (number == 58 and event["action"] == "labeled"
            and event["label"]["name"] == "native-listing-build3-iphone-painted-intel-r11"
            and os.environ["GITHUB_RUN_ATTEMPT"] == "1"
            and os.environ["GITHUB_REF"] == f"refs/pull/{number}/merge"
            and re.fullmatch(r"[1-9][0-9]*", run)
            and all(re.fullmatch(r"[0-9a-f]{40}", value) for value in refs.values())):
        raise SystemExit("Unexpected screenshot workflow provenance.")
    return dict(pullRequest=number, runId=run, runAttempt=1, **refs)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def select(family, inventories):
    for name in DEVICES[family]:
        match = [row for row in inventories.get(RUNTIME, [])
                 if row.get("name") == name and row.get("isAvailable") is True
                 and re.fullmatch(r"com\.apple\.CoreSimulator\.SimDeviceType\.[A-Za-z0-9-]+",
                                  row.get("deviceTypeIdentifier", ""))]
        if match:
            return name, match[0]["deviceTypeIdentifier"]
    raise RuntimeError(f"No approved {family} simulator on the pinned runtime.")


def check_runtime(family):
    command = ["xcrun", "simctl", "list", "devices", "available", "-j"]
    try:
        raw = subprocess.check_output(command, timeout=90)
    except subprocess.TimeoutExpired:
        print("CoreSimulator device inventory timed out; retrying the read-only check once.", file=sys.stderr)
        try:
            raw = subprocess.check_output(command, timeout=90)
        except subprocess.TimeoutExpired:
            raise SystemExit("CoreSimulator device inventory timed out twice on the pinned runner.") from None
    devices = json.loads(raw)["devices"]
    return {family: select(family, devices)[0]}


def png_size(path):
    head = path.read_bytes()[:33]
    if len(head) != 33 or not head.startswith(b"\x89PNG\r\n\x1a\n\x00\x00\x00\x0dIHDR"):
        raise RuntimeError("CoreSimulator did not produce an original PNG.")
    return struct.unpack(">II", head[16:24])


def capture_original(sim, udid, destination, expected_size):
    time.sleep(3)
    for attempt in range(2):
        if attempt:
            time.sleep(6)
        with tempfile.TemporaryDirectory(dir=destination.parent, prefix=".capture-") as directory:
            candidate = Path(directory) / destination.name
            try:
                sim("io", udid, "screenshot", str(candidate), timeout=90)
            except subprocess.TimeoutExpired:
                if attempt:
                    raise
                print("CoreSimulator screenshot timed out. Retrying once.", flush=True)
                continue
            size = png_size(candidate)
            if size != expected_size:
                raise RuntimeError("Original iPhone screenshot dimensions differ.")
            with candidate.open("rb") as stream:
                stream.seek(-12, os.SEEK_END)
                if stream.read() != b"\x00\x00\x00\x00IEND\xaeB\x60\x82":
                    raise RuntimeError("CoreSimulator screenshot is incomplete.")
            if not has_visible_content(candidate.read_bytes(), expected_size):
                if attempt:
                    raise RuntimeError("CoreSimulator framebuffer still lacks visible app content.")
                print("CoreSimulator framebuffer lacks visible app content. Retrying once.", flush=True)
                continue
            candidate.rename(destination)
            return size


def seed(controls, state):
    account = controls.ios_reminder_inputs(state)
    week = date.fromisoformat(account["target"])
    title = "Courgette and basil pasta"
    items = [
        dict(id="fixture-tomatoes", name="Cherry tomatoes", category="Vegetables", state="buy", manual=True),
        dict(id="fixture-basil", name="Fresh basil", category="Vegetables", state="buy", manual=True),
        dict(id="fixture-oats", name="Rolled oats", category="Pantry", state="basket", manual=True),
    ]
    for item in items:
        item.update(quantity=None, unit="", updated=False, contributions=[])
    with closing(sqlite3.connect(state / "app.db", timeout=10)) as db, db:
        owner, = db.execute("SELECT user_id FROM users WHERE email = ?", (account["email"],)).fetchone()
        row = db.execute("UPDATE meals SET recipetitle = ? WHERE creator_id = ? AND recipetitle = ?",
                         (title, owner, account["mealTitle"]))
        if row.rowcount != 1:
            raise RuntimeError("Expected the single synthetic fixture meal.")
        for day, other in [(0, "Lemon chickpea bowls"), (3, "Roasted carrot wraps")]:
            db.execute("INSERT INTO meals(creator_id,creationdate,recipetitle) VALUES(?,?,?)",
                       (owner, (week + timedelta(days=day)).isoformat(), other))
        fixture = json.dumps(dict(week=week.isoformat(), revision=1, sourceVersion="", meals=[], items=items))
        db.execute("INSERT INTO shopping_lists(user_id,week,revision,body) VALUES(?,?,1,?)",
                   (owner, week.isoformat(), fixture))
    return dict(account, mealTitle=title)


def boot_device(sim, udid):
    sim("boot", udid, timeout=90)
    try:
        sim("bootstatus", udid, timeout=240)
    except subprocess.TimeoutExpired:
        booted = json.loads(sim("list", "devices", "booted", "-j", timeout=30))["devices"]
        if not any(row.get("udid") == udid and row.get("state") == "Booted" for row in booted.get(RUNTIME, [])):
            raise RuntimeError("The exact disposable simulator did not boot.") from None
        print("CoreSimulator reports the exact device Booted after setup timed out.", flush=True)


def prepare_device(sim, stack, discard, family, device_type, ca):
    for attempt in (1, 2):
        with ExitStack() as pending:
            udid = sim("create", "MyChef listing " + family, device_type, RUNTIME, timeout=90)
            if not re.fullmatch(r"[a-fA-F0-9]{8}(?:-[a-fA-F0-9]{4}){3}-[a-fA-F0-9]{12}", udid):
                raise RuntimeError("Unexpected disposable simulator identifier.")
            pending.callback(discard, udid)
            print(f"{family}: booting disposable simulator, attempt {attempt}.", flush=True)
            boot_device(sim, udid)
            print(f"{family}: importing the isolated TLS root.", flush=True)
            try:
                sim("keychain", udid, "add-root-cert", ca, timeout=150)
            except subprocess.TimeoutExpired:
                if attempt == 2:
                    raise RuntimeError("The fresh simulator TLS root import timed out.") from None
                print(f"{family}: retiring the first simulator before one fresh-device recovery.", flush=True)
                sim("shutdown", udid, timeout=60)
                sim("delete", udid, timeout=60)
                pending.pop_all()
                continue
            stack.callback(pending.pop_all().close)
            return udid


def device_capture(controls, root, app, family, output):
    tool = Path(controls.command("xcrun", "--find", "simctl")).resolve(strict=True)
    if not tool.is_relative_to(Path(controls.ENV["DEVELOPER_DIR"]).resolve()):
        raise RuntimeError("Unexpected CoreSimulator tool.")
    def sim(*args, timeout=120):
        return controls.command(str(tool), *args, timeout=timeout)

    choices = json.loads(sim("list", "devices", "available", "-j", timeout=30))["devices"]
    model, device_type = select(family, choices)
    with tempfile.TemporaryDirectory(prefix="mychef-listing-") as directory, ExitStack() as stack:
        state = Path(directory).resolve()
        ca, events, _, connection_accepted = controls.fixture(state, stack)
        account = seed(controls, state)
        def discard(udid):
            for operation in ("shutdown", "delete"):
                try:
                    subprocess.run([str(tool), operation, udid], env=controls.ENV, check=False,
                                   stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=30)
                except subprocess.TimeoutExpired:
                    print("Disposable simulator cleanup timed out: " + operation, flush=True)

        udid = prepare_device(sim, stack, discard, family, device_type, ca)

        def reboot_before_network():
            sim("shutdown", udid, timeout=60)
            boot_device(sim, udid)

        print(f"{family}: installing the verified simulator app.", flush=True)
        sim("install", udid, str(app), timeout=150)
        container = Path(sim("get_app_container", udid, controls.APP, "data", timeout=150)).resolve(strict=True)
        data = (container / "tmp").resolve(strict=True)
        if not data.is_dir() or data.parent != container:
            raise RuntimeError("Unexpected disposable data container.")
        (data / "mychef-reminder-fixture.json").write_text(json.dumps(account))
        controls.launch_ios_initial(
            lambda: sim("launch", udid, controls.APP, "--mychef-listing-fixture",
                        "-AppleLanguages", "(en-GB)", "-AppleLocale", "en_GB", timeout=150),
            reboot_before_network, connection_accepted.is_set,
        )
        fence = data / "mychef-listing-network-verified"
        controls.wait_for(lambda: fence.is_file() and fence.read_text() == "loopback-only",
                          f"{family} simulator native network policy", seconds=30)
        status = data / "mychef-listing-ui-status"

        def wait_stage(ready, description, seconds):
            try:
                controls.wait_for(ready, description, seconds=seconds)
            except RuntimeError:
                admitted = {"session", "login", "refresh", "profile", "menus"}
                evidence = sorted({(method, route, code // 100) for method, route, code in events
                                   if route in admitted and method in ("GET", "POST") and 100 <= code <= 599})
                try:
                    with status.open("rb") as stream:
                        ui_state = stream.read(80).decode("ascii")
                except (OSError, UnicodeError):
                    ui_state = "unavailable"
                if ui_state not in {"signed-out", "navigation-missing", "week-pending", "meal-pending",
                                    "shopping-pending", "view-pending", "paint-pending", "ready"}:
                    ui_state = "unavailable"
                print(json.dumps({"fixtureRouteStatusClasses": evidence, "listingUiState": ui_state}), flush=True)
                raise

        wait_stage(lambda: ("POST", "login", 200) in events, f"{family} verified local HTTPS sign-in", seconds=120)
        meals_ready = data / "mychef-meals-ready"
        wait_stage(lambda: meals_ready.is_file() and meals_ready.read_text() == "ready",
                   f"{family} meals listing content", seconds=125)
        (data / "mychef-capture-shopping").touch()
        shopping_ready = data / "mychef-shopping-ready"
        wait_stage(lambda: shopping_ready.is_file() and shopping_ready.read_text() == "ready",
                   f"{family} shopping listing content", seconds=125)
        image = output / "iphone-shopping.png"
        size = capture_original(sim, udid, image, DEVICES[family][model])
        return [dict(device=model, runtime=RUNTIME, screen="shopping", locale="en-GB",
                     loopbackLoginVerified=True, cloudMediaRejectedInPolicyProbe=True, framebufferContentVerified=True,
                     file=image.name, dimensions=size, sha256=sha(image.read_bytes()))]


def main():
    os.umask(0o077)
    family = os.environ.get("LISTING_FAMILY")
    if family != "iphone":
        raise SystemExit("Expected the reviewed iPhone simulator family.")
    if sys.argv[1:] == ["--check-runtime"]:
        print(json.dumps(check_runtime(family), sort_keys=True))
        return
    provenance = run_identity()
    root, app, output, manifest_path = (Path(arg).resolve() for arg in sys.argv[1:])
    sys.path.insert(0, str(root / "scripts"))
    os.environ["NATIVE_IDENTITY_LANE"] = "app"
    os.environ["NATIVE_PLATFORM"] = "ios-simulator"
    import test_native_installed as controls

    os.chdir(root)
    info = plistlib.loads((app / "Info.plist").read_bytes())
    if (info["CFBundleIdentifier"], info["CFBundleShortVersionString"], info["CFBundleVersion"],
            info["CFBundleSupportedPlatforms"]) != ("dev.mychef.app", "1.0.0", "3", ["iPhoneSimulator"]):
        raise SystemExit("Simulator app identity differs.")
    manifest = json.loads(manifest_path.read_bytes())
    if manifest["sourceCommit"] != SOURCE or manifest["bundleSha256"] != "5a35cf0c493eda9bc9f782cccaa63eb784adc7c5bb2e473cfcc9a3db0775c5ab":
        raise SystemExit("Production manifest identity differs.")
    for asset in manifest["assets"]:
        resource = (app / "public" / asset["path"]).resolve(strict=True)
        if not resource.is_relative_to(app / "public") or sha(resource.read_bytes()) != asset["sha256"]:
            raise SystemExit("App visual asset differs from the accepted Build 3 bundle.")
    verify_web_boundary(app)
    output.mkdir(mode=0o700)
    captures = device_capture(controls, root, app, family, output)
    receipt = dict(source=SOURCE, build="1.0.0 (3)", package="dev.mychef.app", capture="unsigned simulator fixture",
                   appBinarySha256=sha((app / "App").read_bytes()), assetManifestSha256=sha(manifest_path.read_bytes()),
                   github=provenance, family=family, runnerArchitecture=os.uname().machine, images=captures)
    (output / "capture-receipt.json").write_text(json.dumps(receipt, indent=2) + "\n")


if __name__ == "__main__":
    main()
