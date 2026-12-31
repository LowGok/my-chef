import { afterEach, expect, test } from "bun:test";
import { createHash } from "node:crypto";
import { mkdtemp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { nativeIdentity } from "./native-identity";
import {
  createMobileConfig,
  prepareMobileBundle,
  verifyMobileBundle,
} from "./mobile-build";

const temporary: string[] = [];
afterEach(async () => {
  for (const p of temporary.splice(0)) await rm(p, {recursive: true, force: true});
});

test("only the explicit current Preview and approved app identities can be selected", () => {
  expect(nativeIdentity("preview")).toEqual({lane: "preview", appId: "com.gkldevelopment.mychef.preview", appName: "MyChef Preview"});
  expect(nativeIdentity("app")).toEqual({lane: "app", appId: "dev.mychef.app", appName: "MyChef"});
  for (const invalid of ["", "production", "release", "dev.mychef.preview", undefined, null, {}, " app", "APP"]) {
    expect(() => nativeIdentity(invalid)).toThrow();
  }
});

test("both native identities keep the same private API and browser isolation", () => {
  for (const lane of ["preview", "app"] as const) {
    const config = createMobileConfig("https://fixture.tailtest.ts.net:8990", "preview", lane);
    expect(config.appId).toBe(nativeIdentity(lane).appId);
    expect(config.plugins.MyChefNative.identityLane).toBe(lane);
    expect(config.plugins.MyChefNative.apiOrigin).toBe("https://fixture.tailtest.ts.net:8990");
    expect(config.server.url).toBeUndefined();
    expect(config.server.allowNavigation).toEqual([]);
    expect(config.android.zoomEnabled).toBe(true);
    for (const origin of ["https://mychef.dev", "http://localhost", "https://foreign.test", "https://fixture.tailtest.ts.net/path"]) {
      expect(() => createMobileConfig(origin, "preview", lane)).toThrow();
    }
  }
});

test("prepared manifest binds lane, config and bytes even after a caller recomputes its digest", async () => {
  const root = await mkdtemp(join(tmpdir(), "mychef-identity-manifest-"));
  temporary.push(root);
  const source = join(root, "source"), output = join(root, "candidate");
  await mkdir(source);
  await writeFile(join(source, "index.html"), "<html><head></head><body>Fixture</body></html>");
  const manifest = await prepareMobileBundle(source, output,
    createMobileConfig("https://localhost:8990", "preview", "app"), "b".repeat(40));
  expect(manifest.version).toBe(2);
  expect(manifest.identityLane).toBe("app");
  await expect(verifyMobileBundle(output)).resolves.toEqual(manifest);

  const original = JSON.parse(await readFile(join(output, "bundle-manifest.json"), "utf8"));
  for (const variant of ["lane", "appId", "configLane", "missingLane"]) {
    const tampered = structuredClone(original);
    if (variant === "lane") tampered.identityLane = "preview";
    if (variant === "appId") tampered.config.appId = nativeIdentity("preview").appId;
    if (variant === "configLane") tampered.config.plugins.MyChefNative.identityLane = "preview";
    if (variant === "missingLane") delete tampered.identityLane;
    const {bundleSha256: _, ...evidence} = tampered;
    tampered.bundleSha256 = createHash("sha256").update(JSON.stringify(evidence)).digest("hex");
    await writeFile(join(output, "bundle-manifest.json"), JSON.stringify(tampered));
    await writeFile(join(output, "runtime-config.json"), JSON.stringify(tampered.config));
    await expect(verifyMobileBundle(output)).rejects.toThrow();
  }
});

test("a selected identity cannot package a substituted app or invalid lane", async () => {
  const root = await mkdtemp(join(tmpdir(), "mychef-identity-reject-"));
  temporary.push(root);
  const source = join(root, "source");
  await mkdir(source);
  await writeFile(join(source, "index.html"), "<html><head></head><body>Fixture</body></html>");
  const config = createMobileConfig("https://localhost:8990", "preview", "app");
  const invalid = {...config, appId: nativeIdentity("preview").appId};
  await expect(prepareMobileBundle(source, join(root,"out"), invalid, "b".repeat(40))).rejects.toThrow();
});

test("unsigned public bundle uses the exact production tuple and stays out of private delivery", async () => {
  const root = await mkdtemp(join(tmpdir(), "mychef-public-bundle-"));
  temporary.push(root);
  const source = join(root, "source"), output = join(root, "candidate");
  const commit = "c".repeat(40);
  await mkdir(source);
  await writeFile(join(source, "index.html"), "<html><head></head><body>Fixture</body></html>");

  const script = join(import.meta.dir, "mobile-build.ts");
  const run = (...args: string[]) => Bun.spawnSync([process.execPath, script, ...args]);
  const prepared = run("prepare-public", source, output, commit);
  expect(prepared.exitCode, prepared.stderr.toString()).toBe(0);
  const { verifyPublicMobileBundle } = await import("./mobile-build");
  const manifest = await verifyPublicMobileBundle(output);
  expect(manifest.sourceCommit).toBe(commit);
  expect(manifest.environment).toBe("production");
  expect(manifest.identityLane).toBe("public-app");
  expect(manifest.config.appId).toBe("dev.mychef.app");
  expect(manifest.config.plugins.MyChefNative).toEqual({
    apiOrigin: "https://mychef.dev",
    identityLane: "public-app",
  });
  expect(manifest.config.server.url).toBeUndefined();
  expect(manifest.config.server.allowNavigation).toEqual([]);
  expect(manifest.config.ios.webContentsDebuggingEnabled).toBe(false);
  expect(await readFile(join(output, "embedded", "index.html"), "utf8")).toContain("connect-src 'none'");
  await expect(verifyMobileBundle(output)).rejects.toThrow();
  expect(run("verify", output).exitCode).not.toBe(0);
  expect(run("verify-public", output).exitCode).toBe(0);
  expect(run("prepare", source, join(root, "wrong"), "https://mychef.dev", commit, "app").exitCode).not.toBe(0);
  expect(run("prepare-public", source, join(root, "wrong"), commit, "https://localhost").exitCode).not.toBe(0);

  const privateOutput = join(root, "pilot");
  const pilot = await prepareMobileBundle(source, privateOutput,
    createMobileConfig("https://localhost:8990", "preview", "app"), commit);
  await expect(verifyMobileBundle(privateOutput)).resolves.toEqual(pilot);
  await expect(verifyPublicMobileBundle(privateOutput)).rejects.toThrow();

  const changed = structuredClone(manifest);
  changed.config.plugins.MyChefNative.apiOrigin = "https://localhost:8990";
  const {bundleSha256: _, ...evidence} = changed;
  changed.bundleSha256 = createHash("sha256").update(JSON.stringify(evidence)).digest("hex");
  await writeFile(join(output, "bundle-manifest.json"), JSON.stringify(changed));
  await writeFile(join(output, "runtime-config.json"), JSON.stringify(changed.config));
  await expect(verifyPublicMobileBundle(output)).rejects.toThrow();
});

test("native build commands bind package identity independently of the compile namespace", async () => {
  const {nativeBuildPlan} = await import("./mobile-hosted");
  const {compilePlan} = await import("./mobile-compile");
  const version = {version: "0.1.0", build: 10};
  for (const lane of ["preview","app"] as const) {
    const id = nativeIdentity(lane).appId;
    expect(nativeBuildPlan("android", version, lane)).toContain(`-PmychefIdentityLane=${lane}`);
    expect(nativeBuildPlan("ios-simulator", version, lane)).toContain(`PRODUCT_BUNDLE_IDENTIFIER=${id}`);
    expect(compilePlan("ios-device", false, undefined, lane)).toContain(`PRODUCT_BUNDLE_IDENTIFIER=${id}`);
    expect(compilePlan("android", false, undefined, lane)).toContain(`-PmychefIdentityLane=${lane}`);
    if(lane==="app")expect(compilePlan("ios-device",false,undefined,lane)).toContain("CODE_SIGN_ENTITLEMENTS=App/AppIdentity.entitlements");
    else expect(compilePlan("ios-device",false,undefined,lane)).not.toContain("CODE_SIGN_ENTITLEMENTS=App/AppIdentity.entitlements");
  }
});

test("the public Android plan binds Play app identity, version and strict unsigned delivery", async () => {
  const root = await mkdtemp(join(tmpdir(), "mychef-public-android-plan-"));
  temporary.push(root);
  const source = join(root, "web");
  const output = join(root, "native");
  const commit = "f".repeat(40);
  await mkdir(source);
  await writeFile(join(source, "index.html"), "<html><head></head><body>Fixture</body></html>");
  const prepare = Bun.spawnSync([process.execPath, join(import.meta.dir, "mobile-build.ts"), "prepare-public", source, output, commit]);
  expect(prepare.exitCode).toBe(0);
  const plan = (revision: string, versionCode: string, ...firebase: string[]) => Bun.spawnSync([
    process.execPath, join(import.meta.dir, "mobile-compile.ts"), "plan-public-android", output, revision, versionCode, ...firebase,
  ]);
  const result = plan(commit, "5");
  expect(result.exitCode).toBe(0);
  const data = JSON.parse(result.stdout.toString());
  expect(data).toMatchObject({
    sourceCommit: commit, appId: "dev.mychef.app", origin: "https://mychef.dev",
    versionName: "1.0.0", versionCode: 5, signingAllowed: false,
  });
  expect(data.command).toContain("--dependency-verification=strict");
  expect(data.command).toContain("-PmychefIdentityLane=public-app");
  expect(data.command.slice(-2)).toEqual([":app:lintRelease", ":app:bundleRelease"]);
  expect(plan("d".repeat(40), "5").exitCode).not.toBe(0);
  expect(plan(commit, "2147483648").exitCode).not.toBe(0);
  expect(data.command.some((value: string) => value.includes("Firebase"))).toBe(false);

  const receipt = join(root, "approved-firebase.json");
  const receiptSha = "a".repeat(64);
  const optedIn = plan(commit, "5", receipt, receiptSha);
  expect(optedIn.exitCode, optedIn.stderr.toString()).toBe(0);
  const pushPlan = JSON.parse(optedIn.stdout.toString());
  expect(pushPlan.signingAllowed).toBe(false);
  expect(pushPlan.command).toContain(`-PmychefPublicFirebaseReceipt=${receipt}`);
  expect(pushPlan.command).toContain(`-PmychefPublicFirebaseReceiptSha256=${receiptSha}`);
  expect(pushPlan.command).not.toContain("-PmychefPushPreview=true");
  expect(plan(commit, "5", receipt).exitCode).not.toBe(0);
  expect(plan(commit, "5", "relative.json", receiptSha).exitCode).not.toBe(0);
  expect(plan(commit, "5", receipt, "invalid").exitCode).not.toBe(0);
});

test("the public iPhone plan binds Apple 1.0.0 and unsigned compilation to the exact production manifest", async () => {
  const root = await mkdtemp(join(tmpdir(), "mychef-public-ios-plan-"));
  temporary.push(root);
  const source = join(root, "source"), output = join(root, "output");
  const commit = "1".repeat(40);
  await mkdir(source);
  await writeFile(join(source, "index.html"), "<html><head></head><body>Fixture</body></html>");
  const prepared = Bun.spawnSync([process.execPath, join(import.meta.dir, "mobile-build.ts"), "prepare-public", source, output, commit]);
  expect(prepared.exitCode, prepared.stderr.toString()).toBe(0);
  const run = (directory: string, revision: string, build: string) =>
    Bun.spawnSync([process.execPath, join(import.meta.dir, "mobile-compile.ts"), "plan-public-ios", directory, revision, build]);
  const result = run(output, commit, "12");
  expect(result.exitCode, result.stderr.toString()).toBe(0);
  const plan = JSON.parse(result.stdout.toString());
  expect(plan).toMatchObject({
    sourceCommit: commit, appId: "dev.mychef.app", origin: "https://mychef.dev",
    draftVersion: "1.0.0", bundleVersion: "1.0.0", build: 12, signingAllowed: false,
  });
  expect(plan.command).toContain("MARKETING_VERSION=1.0.0");
  expect(plan.command).toContain("PRODUCT_BUNDLE_IDENTIFIER=dev.mychef.app");
  expect(plan.command).toContain("CODE_SIGNING_ALLOWED=NO");
  expect(plan.command).toContain("ASSETCATALOG_COMPILER_APPICON_NAME=AppIconPublic");
  expect(plan.command).toContain("CODE_SIGN_ENTITLEMENTS=App/AppIdentity.entitlements");
  expect(plan.command.at(-1)).toBe("build");
  expect(run(output, "2".repeat(40), "12").exitCode).not.toBe(0);
  expect(run(output, commit, "0").exitCode).not.toBe(0);
  expect(run(output, commit, "12.0").exitCode).not.toBe(0);
  const pilot = join(root, "pilot");
  await prepareMobileBundle(source, pilot, createMobileConfig("https://localhost:8977", "preview", "app"), commit);
  expect(run(pilot, commit, "12").exitCode).not.toBe(0);
  const { compilePlan } = await import("./mobile-compile");
  expect(compilePlan("ios-device", false, undefined, "app")).toContain("MARKETING_VERSION=0.1.0");
  for (const lane of ["preview", "app"] as const) {
    expect(compilePlan("ios-device", false, undefined, lane))
      .not.toContain("ASSETCATALOG_COMPILER_APPICON_NAME=AppIconPublic");
  }
});

test("the actual JVM package guard rejects a copied config from the sibling app", async () => {
  const output = await mkdtemp(join(tmpdir(), "mychef-native-identity-jvm-"));
  temporary.push(output);
  const source = join(import.meta.dir, "../mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/NativeAppIdentity.java");
  const harness = join(output,"IdentityContract.java");
  await writeFile(harness, `import com.gkldevelopment.mychef.preview.NativeAppIdentity;
public class IdentityContract {
  public static void main(String[] args) {
    if (!NativeAppIdentity.appOpeningLink("app","https://mychef.dev/app/open")) throw new AssertionError("Missing exact app link");
    for (String value: new String[]{"https://mychef.dev/app/open?x=1","https://mychef.dev/app/open#x","https://mychef.dev:443/app/open","https://mychef.dev/app/%6fpen"}) if (NativeAppIdentity.appOpeningLink("app",value)) throw new AssertionError("Non-exact app link accepted");
    if (NativeAppIdentity.appOpeningLink("preview","https://mychef.dev/app/open")) throw new AssertionError("Preview claims app link");
    if (!NativeAppIdentity.apiPath("app", "/api/native/v1/shopping/2026-11-16?x=a%20b").equals("/api/native/app/v1/shopping/2026-11-16?x=a%20b")) throw new AssertionError("Candidate uses wrong ingress");
    if (!NativeAppIdentity.apiPath("preview", "/api/native/v1/profile").equals("/api/native/v1/profile")) throw new AssertionError("Preview ingress changed");
    try { NativeAppIdentity.apiPath("app", "/api/native/app/v1/profile"); throw new AssertionError("Arbitrary bridge route accepted"); } catch (IllegalArgumentException expected) {}
    NativeAppIdentity.require("dev.mychef.app", "app");
    NativeAppIdentity.require("com.gkldevelopment.mychef.preview", "preview");
    for (String[] pair: new String[][]{
      {"dev.mychef.app","preview"}, {"com.gkldevelopment.mychef.preview","app"},
      {"foreign.app","app"}, {"dev.mychef.app","release"}
    }) {
      try { NativeAppIdentity.require(pair[0],pair[1]); }
      catch (IllegalArgumentException expected) { continue; }
      throw new AssertionError("Identity mismatch accepted");
    }
  }
}`);
  const compile = Bun.spawnSync(["javac","--release","17","-d",output,source,join(source,"../NativeBoundary.java"),harness]);
  expect(compile.exitCode,compile.stderr.toString()).toBe(0);
  const run = Bun.spawnSync(["java","-cp",output,"IdentityContract"]);
  expect(run.exitCode,run.stderr.toString()).toBe(0);
});

test("the public iOS bridge keeps APNs bytes in native memory", async () => {
  const plugIn = await readFile(join(import.meta.dir, "../mobile/ios/App/App/MyChefNativePlugin.swift"), "utf8");
  const runtime = await readFile(join(import.meta.dir, "../mobile/ios/App/App/NativeRuntime.swift"), "utf8");
  const callback = plugIn.slice(plugIn.indexOf("@objc func reminderRegistration"), plugIn.indexOf("@objc func stopReminderRegistration"));
  expect(callback).toContain('if AppleReminderLane(rawValue: identityLane) != nil');
  expect(callback).toContain('"token": NSNull()');
  expect(callback).toContain('"nativeGeneration": generation.map');
  const routed = plugIn.slice(plugIn.indexOf("@objc func request"), plugIn.indexOf("private func startAppleReminderWork"));
  expect(routed).toContain('AppleReminderLane.registrationPath(path, lane: identityLane)');
  expect(routed).toContain('guard call.options["body"] == nil');
  expect(routed).toContain('startAppleReminderWork(call, id: requestId');
  const publicOrdinary = runtime.slice(runtime.indexOf("static func publicOrdinaryPath"), runtime.indexOf("static func apiPath"));
  expect(publicOrdinary).toContain('case "email/verification/resend", "email/verification/confirm": allowed = method == "POST"');
  expect(publicOrdinary).toContain('case "planning-reminders/installation": allowed = method == "DELETE"');
});

test("the generic public Android request path keeps its anonymous policy probe guard", async () => {
  const output = await mkdtemp(join(tmpdir(), "mychef-public-bridge-jvm-"));
  temporary.push(output);
  const bridge = join(import.meta.dir, "../mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview");
  const harness = join(output, "PublicBridgeContract.java");
  await writeFile(harness, `import com.gkldevelopment.mychef.preview.NativeAppIdentity;
import java.util.Map;
public class PublicBridgeContract {
  public static void main(String[] args) {
    String site = "https://mychef.dev", lane = "public-app", id = "dev.mychef.app";
    String status = "/api/native/v1/identity-status";
    if (!NativeAppIdentity.apiOrigin(id, lane, site).toString().equals(site)) throw new AssertionError("Production origin changed");
    if (!NativeAppIdentity.apiPath(lane, status).equals("/api/native/app/v1/identity-status")) throw new AssertionError("Production route changed");
    NativeAppIdentity.requirePublicProbe(lane, "GET", status, Map.of("accept", "application/json"), "");
    for (String invalid : new String[]{site + "/", site + ":443", "https://localhost:8977", "https://mychef.dev.example.test"}) {
      rejects(() -> NativeAppIdentity.apiOrigin(id, lane, invalid));
    }
    rejects(() -> NativeAppIdentity.apiOrigin("com.gkldevelopment.mychef.preview", lane, site));
    rejects(() -> NativeAppIdentity.apiOrigin(id, "app", site));
    rejects(() -> NativeAppIdentity.requirePublicProbe(lane, "GET", status + "?a=1", Map.of(), ""));
    rejects(() -> NativeAppIdentity.requirePublicProbe(lane, "POST", status, Map.of(), ""));
    rejects(() -> NativeAppIdentity.requirePublicProbe(lane, "GET", "/api/native/v1/profile", Map.of(), ""));
    rejects(() -> NativeAppIdentity.requirePublicProbe(lane, "GET", status, Map.of("authorization", "fixture"), ""));
    rejects(() -> NativeAppIdentity.requirePublicProbe(lane, "GET", status, Map.of(), "eA=="));
    String subscriber = NativeAppIdentity.SUBSCRIBER_PREFIX + "status";
    if (!NativeAppIdentity.publicSubscriberStatusPath(lane, "POST", subscriber).equals("/api/native/app/v1/subscription/status"))
      throw new AssertionError("Wrong subscriber status route");
    rejects(() -> NativeAppIdentity.publicSubscriberStatusPath("app", "POST", subscriber));
    rejects(() -> NativeAppIdentity.publicSubscriberStatusPath("preview", "POST", subscriber));
    rejects(() -> NativeAppIdentity.publicSubscriberStatusPath(lane, "GET", subscriber));
    rejects(() -> NativeAppIdentity.publicSubscriberStatusPath(lane, "POST", subscriber + "?account=2"));
    rejects(() -> NativeAppIdentity.publicSubscriberStatusPath(lane, "POST", NativeAppIdentity.SUBSCRIBER_PREFIX + "restore"));
    rejects(() -> NativeAppIdentity.publicSubscriberStatusPath(lane, "POST", NativeAppIdentity.SUBSCRIBER_PREFIX + "checkout"));
    NativeAppIdentity.requirePublicProbe("app", "POST", "/api/native/v1/profile", Map.of("authorization", "fixture"), "eA==");
    String ordinary = "/api/native/v1/ordinary/";
    for (String op : new String[]{"email/verification/resend","email/verification/confirm"}) {
      if (!NativeAppIdentity.publicOrdinaryPath(lane,"POST",ordinary + op).equals("/api/native/app/v1/" + op))
        throw new AssertionError("Missing authenticated verification");
      rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane,"GET",ordinary+op));
      rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane,"POST",ordinary+op+"?x=1"));
      rejects(() -> NativeAppIdentity.publicOrdinaryPath("preview","POST",ordinary+op));
    }
    if (!NativeAppIdentity.publicOrdinaryPath(lane, "POST", ordinary + "account/deletion").equals("/api/native/app/v1/account/deletion")) throw new AssertionError("Wrong deletion route");
    if (!NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "menus?from=2026-12-07").equals("/api/native/app/v1/menus?from=2026-12-07")) throw new AssertionError("Wrong Meals route");
    for (String detail : new String[]{"menus/1", "recipes/9223372036854775807"}) {
      if (!NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + detail).equals("/api/native/app/v1/" + detail)) throw new AssertionError("Wrong meal detail route");
      rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "PUT", ordinary + detail));
      rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + detail + "?owner=1"));
    }
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "recipes/%31"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "menus/0"));
    String plan = "planner-permissions/" + "a".repeat(32);
    for (String action : new String[]{"/prepare", "/allow"}) {
      if (!NativeAppIdentity.publicOrdinaryPath(lane, "POST", ordinary + plan + action).equals("/api/native/app/v1/" + plan + action)) throw new AssertionError("Wrong planner action route");
      rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + plan + action));
    }
    for (String method : new String[]{"GET", "DELETE"}) {
      if (!NativeAppIdentity.publicOrdinaryPath(lane, method, ordinary + plan).equals("/api/native/app/v1/" + plan)) throw new AssertionError("Wrong planner record route");
    }
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + plan + "?owner=1"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "POST", ordinary + plan + "/cancel"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "planner-permissions/" + "A".repeat(32)));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath("preview", "POST", ordinary + plan + "/allow"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath("app", "POST", ordinary + "session"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath("preview", "GET", ordinary + "profile"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "account/deletion"));
    for (String[] route: new String[][]{
      {"GET","planning-reminders"},{"PUT","planning-reminders"},{"PUT","planning-reminders/installation"},
      {"DELETE","planning-reminders/installation"},{"POST","planning-reminders/open"}
    }) {
      if (!NativeAppIdentity.publicOrdinaryPath(lane, route[0], ordinary + route[1]).equals("/api/native/app/v1/" + route[1])) throw new AssertionError("Wrong reminder route");
      rejects(() -> NativeAppIdentity.publicOrdinaryPath("app", route[0], ordinary + route[1]));
      rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, route[0], ordinary + route[1] + "?unexpected=1"));
    }
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "planning-reminders/installation"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "DELETE", ordinary + "planning-reminders/open"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "POST", ordinary + "billing/checkout"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "reviewer/profile"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "GET", ordinary + "profile?user=42"));
    rejects(() -> NativeAppIdentity.publicOrdinaryPath(lane, "PUT", ordinary + "shopping/%32"));

  }
  static void rejects(Runnable attempt) {
    try { attempt.run(); } catch (IllegalArgumentException expected) { return; }
    throw new AssertionError("Unapproved production bridge request");
  }
}`);
  const compile = Bun.spawnSync([
    "javac", "--release", "17", "-d", output,
    join(bridge, "NativeBoundary.java"), join(bridge, "NativeAppIdentity.java"), harness,
  ]);
  expect(compile.exitCode, compile.stderr.toString()).toBe(0);
  const run = Bun.spawnSync(["java", "-cp", output, "PublicBridgeContract"]);
  expect(run.exitCode, run.stderr.toString()).toBe(0);
});

test("the public iOS subscriber probe is bound to the exact POST and JSON-only headers", async () => {
  const swift = await readFile(join(import.meta.dir, "../mobile/ios/App/App/NativeRuntime.swift"), "utf8");
  const route = swift.slice(swift.indexOf("static func publicSubscriberStatusPath"), swift.indexOf("static func publicOrdinaryPath"));
  expect(route).toContain('guard isPublic(lane), method == "POST", logicalPath == subscriberPrefix + "status"');
  expect(route).toContain('return "/api/native/app/v1/subscription/status"');
  const bridge = await readFile(join(import.meta.dir, "../mobile/ios/App/App/MyChefNativePlugin.swift"), "utf8");
  expect(bridge).toContain('guard headers.count == 2, headers["accept"] as? String == "application/json"');
  expect(bridge).toContain('headers["content-type"] as? String == "application/json"');
  expect(bridge).toContain('bytes.count <= (subscriber ? 4096 : 24 * 1024 * 1024)');
});

test("iOS App Store restore keeps the transaction native and finishes only after MyChef receipt confirmation", async () => {
  const root = join(import.meta.dir, "../mobile/ios/App");
  const project = await readFile(join(root, "App.xcodeproj/project.pbxproj"), "utf8");
  expect(project.match(/^\s*A11100000000000000000001 \/\* PublicAppleSubscriberRecovery.swift in Sources \*\/ =/gm)).toHaveLength(1);
  expect(project.match(/^\s*A11100000000000000000002 \/\* PublicAppleSubscriberRecovery.swift \*\/ =/gm)).toHaveLength(1);
  const targetSources = project.slice(project.indexOf("/* Begin PBXSourcesBuildPhase section */"), project.indexOf("/* End PBXSourcesBuildPhase section */"));
  expect(targetSources).toContain("A11100000000000000000001 /* PublicAppleSubscriberRecovery.swift in Sources */");
  const plugin = await readFile(join(root, "App/MyChefNativePlugin.swift"), "utf8");
  expect(plugin).toContain('CAPPluginMethod(name: "restorePublicSubscription"');
  const restore = plugin.slice(plugin.indexOf("@objc func restorePublicSubscription"), plugin.indexOf("@objc func publicImage"));
  expect(restore).toContain('NativeAppIdentity.isPublic(identityLane), origin == "https://mychef.dev"');
  expect(restore).toContain('nativeReply(call, ["restored": restored])');
  expect(restore).not.toContain('"receipt"');
  const client = await readFile(join(root, "App/PublicAppleSubscriberRecovery.swift"), "utf8");
  expect(client).toContain("try await AppStore.sync()");
  expect(client).toContain("[(true, Transaction.unfinished), (false, Transaction.currentEntitlements)]");
  expect(client).toContain("guard case .verified(let transaction) = entry, isProduction(transaction)");
  expect(client).toContain('transaction.environmentStringRepresentation == "Production"');
  expect(client).toContain('URL(string: "https://mychef.dev/api/native/app/v1/subscription/restore")');
  expect(client).toContain("configuration.urlCredentialStorage = nil");
  expect(client).toContain("delegate: NativeNoRedirectHTTPDelegate()");
  expect(client).toContain("if response.statusCode == 404 { return nil }");
  expect(client).toContain("guard confirmation.completeStoreTransaction else");
  expect(client).toContain('subscription.store == "apple"');
  expect(client).toMatch(/guard let confirmation = try await restoreWithMyChef[^\n]+\n\s*else \{ continue \}\n\s*if unfinished \{ await transaction\.finish\(\) \}\n\s*if confirmation\.hasActiveAppleSubscription \{ return true \}/);
  expect(client).not.toContain(".purchase(");
});

test("installed probe package selection matches the requested lane and rejects unknown names", () => {
  for (const [lane, id] of [["preview",nativeIdentity("preview").appId],["app",nativeIdentity("app").appId]]) {
    const result = Bun.spawnSync(["python","-c","import sys; sys.path.insert(0,'scripts'); from native_identity import application_id; print(application_id())"], {cwd:join(import.meta.dir,".."),env:{...process.env,NATIVE_IDENTITY_LANE:lane}});
    expect(result.exitCode,result.stderr.toString()).toBe(0);
    expect(result.stdout.toString().trim()).toBe(id);
  }
  const rejected=Bun.spawnSync(["python","-c","import sys; sys.path.insert(0,'scripts'); from native_identity import application_id; application_id()"],{cwd:join(import.meta.dir,".."),env:{...process.env,NATIVE_IDENTITY_LANE:"foreign"}});
  expect(rejected.exitCode).not.toBe(0);
});

test("candidate associations use only the exact public path and preserve Preview manifest behavior",()=>{
 const result=Bun.spawnSync(["python3","-c",`import xml.etree.ElementTree as E, plistlib
from pathlib import Path
base=E.parse('mobile/android/app/src/main/AndroidManifest.xml').getroot()
app=E.parse('mobile/android/app/src/appIdentity/AndroidManifest.xml').getroot()
a='{http://schemas.android.com/apk/res/android}'
links=[f for f in app.findall('./application/activity/intent-filter') if f.find('data') is not None]
assert len(links)==1
link=links[0]
assert link.attrib=={a+'autoVerify':'true'}
assert [d.attrib for d in link.findall('data')]==[{a+'scheme':'https',a+'host':'mychef.dev',a+'path':path} for path in ['/app/open','/app/verify-email']]
assert [n.get(a+'name') for n in link.findall('action')]==['android.intent.action.VIEW']
assert sorted(n.get(a+'name') for n in link.findall('category'))==['android.intent.category.BROWSABLE','android.intent.category.DEFAULT']
app.find('./application/activity').remove(link)
preview_app=base.find('application')
candidate_app=app.find('application')
assert preview_app.get(a+'icon')=='@mipmap/ic_launcher'
assert preview_app.get(a+'roundIcon')=='@mipmap/ic_launcher_round'
assert candidate_app.get(a+'icon')=='$'+'{mychefLauncherIcon}'
assert candidate_app.get(a+'roundIcon')=='$'+'{mychefRoundIcon}'
candidate_app.set(a+'icon',preview_app.get(a+'icon'))
candidate_app.set(a+'roundIcon',preview_app.get(a+'roundIcon'))
def shape(n):return (n.tag,sorted(n.attrib.items()),(n.text or '').strip(),[shape(c) for c in n])
assert shape(base)==shape(app), 'candidate manifest changed unrelated permissions or activities'
with open('mobile/ios/App/App/AppIdentity.entitlements','rb') as f:ent=plistlib.load(f)
assert ent=={
    'aps-environment':'production',
    'com.apple.developer.associated-domains':['applinks:mychef.dev'],
    'com.apple.developer.devicecheck.appattest-environment':'production',
}
with open('mobile/ios/App/App/PushPreview.entitlements','rb') as f:old=plistlib.load(f)
assert old=={'aps-environment':'production'}
`],{cwd:join(import.meta.dir,"..")});
 expect(result.exitCode,result.stderr.toString()).toBe(0);
});

test("the Android reviewer exchange confines the proof and bearer to the native session", async () => {
  const output = await mkdtemp(join(tmpdir(), "mychef-reviewer-jvm-"));
  temporary.push(output);
  const production = join(import.meta.dir, "../mobile/android/app/src/main/java/com/gkldevelopment/mychef/preview/PublicReviewerSession.java");
  const probe = join(import.meta.dir, "native-android/PublicReviewerProbe.java");
  const compile = Bun.spawnSync(["javac", "--release", "17", "-d", output, production, probe]);
  expect(compile.exitCode, compile.stderr.toString()).toBe(0);
  const run = Bun.spawnSync(["java", "-cp", output, "com.gkldevelopment.mychef.preview.PublicReviewerProbe"]);
  expect(run.exitCode, run.stderr.toString()).toBe(0);
});

test("Android restore has a public-only Play dependency and an isolated native transport", async () => {
  const project = join(import.meta.dir, "../mobile/android/app");
  const relative = "java/com/gkldevelopment/mychef/preview/";
  const [gradle, plugin, restore, stub] = await Promise.all([
    readFile(join(project, "build.gradle"), "utf8"),
    readFile(join(project, `src/main/${relative}MyChefNativePlugin.java`), "utf8"),
    readFile(join(project, `src/publicIdentity/${relative}PublicPlaySubscriberRecovery.java`), "utf8"),
    readFile(join(project, `src/noPublicBilling/${relative}PublicPlaySubscriberRecovery.java`), "utf8"),
  ]);
  expect(gradle).toContain("def publicBilling = identityLane == 'public-app'");
  const publicBlocks = Array.from(gradle.matchAll(/if \(publicBilling\) \{([^{}]*)\}/g), (match) => match[1]);
  for (const artifact of ["com.android.billingclient:billing:9.1.0", "com.google.android.play:integrity:1.6.0"]) {
    const declaration = `implementation '${artifact}'`;
    expect(gradle.split(declaration)).toHaveLength(2);
    expect(publicBlocks.some((block) => block.includes(declaration))).toBe(true);
  }
  expect(gradle).toContain("src/noPublicBilling/java");
  expect(stub).not.toContain("com.android.billingclient");
  expect(plugin).toContain("origin != null && NativeAppIdentity.isPublic(identityLane())");
  expect(plugin).toContain("new PublicPlaySubscriberRecovery(getContext(), reviewerHTTP)");
  expect(plugin).toContain('result.put("restored", restored)');
  expect(plugin).toContain("if (playRecovery != null) playRecovery.close()");
  expect(restore).toContain('"https://mychef.dev/api/native/app/v1/subscription/restore"');
  expect(restore).toContain("billing.queryPurchasesAsync");
  expect(restore).toContain("billing.endConnection()");
  expect(restore).toContain('Boolean.TRUE.equals(response.opt("serverCompletionScheduled"))');
  expect(restore).toContain("!confirmation.serverScheduled && !purchase.isAcknowledged()");
  expect(restore).not.toContain("launchBillingFlow");
});

test("the public Play permit records an invocation before the SDK boundary", async () => {
  const output = await mkdtemp(join(tmpdir(), "mychef-public-play-permit-jvm-"));
  temporary.push(output);
  const production = join(import.meta.dir, "../mobile/android/app/src/publicIdentity/java/com/gkldevelopment/mychef/preview/PublicPlayLaunchPermit.java");
  const fixture = join(import.meta.dir, "PublicPlayPermitContract.java");
  const compile = Bun.spawnSync(["javac", "--release", "17", "-d", output, production, fixture]);
  expect(compile.exitCode, compile.stderr.toString()).toBe(0);
  const run = Bun.spawnSync(["java", "-cp", output, "com.gkldevelopment.mychef.preview.PublicPlayPermitContract"]);
  expect(run.exitCode, run.stderr.toString()).toBe(0);
});
