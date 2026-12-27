import { expect, test } from "bun:test";
import {
  hostedInputs,
  matchesHostedAndroidJavaVersion,
  nativeBuildPlan,
  verifyCopiedNativeAssets,
} from "./mobile-hosted";
import { mkdtemp, writeFile, mkdir, rm } from "node:fs/promises";
import { join } from "node:path";
import { tmpdir } from "node:os";
import { resolve } from "node:path";
import {
  compileInputs,
  compilePlan,
  sanitizeCompilerLog,
  verifyCompiledIdentity,
} from "./mobile-compile";

test("hosted Android CI admits only the reviewed Temurin security patch", () => {
  const hosted = [
    'openjdk version "21.0.13.1" 2026-11-17 LTS',
    "OpenJDK Runtime Environment Temurin-21.0.13.1+2 (build 21.0.13.1+2-LTS)",
    "OpenJDK 64-Bit Server VM Temurin-21.0.13.1+2 (build 21.0.13.1+2-LTS, mixed mode, sharing)",
  ].join("\n");
  expect(matchesHostedAndroidJavaVersion(hosted)).toBe(true);
  for (const version of ["21.0.13", "21.0.13.10", "21.0.14", "25.0.2"]) {
    expect(matchesHostedAndroidJavaVersion(hosted.replaceAll("21.0.13.1", version))).toBe(false);
  }
  expect(matchesHostedAndroidJavaVersion(hosted.replaceAll("+2", "+20"))).toBe(false);
  expect(matchesHostedAndroidJavaVersion(hosted.replaceAll("Temurin-", "Other-"))).toBe(false);
});

test("a clean checkout includes the empty Cordova module required by Android Gradle", () => {
  const result = Bun.spawnSync(
    [
      "git",
      "ls-files",
      "--error-unmatch",
      "mobile/android/capacitor-cordova-android-plugins/build.gradle",
      "mobile/android/capacitor-cordova-android-plugins/cordova.variables.gradle",
      "mobile/android/capacitor-cordova-android-plugins/src/main/AndroidManifest.xml",
    ],
    { cwd: resolve(import.meta.dir, ".."), stdout: "pipe", stderr: "pipe" },
  );
  expect(result.exitCode).toBe(0);
});

test("compile-only jobs accept only the owner's labelled public native PR", () => {
  const approvedPR = "2";
  const input = (event: unknown, platform: string, expected = approvedPR) =>
    compileInputs(event, platform, expected);
  const event = {
    action: "labeled",
    number: 2,
    sender: { login: "LowGok" },
    label: { name: "native-compile" },
    repository: { id: 1454481532, full_name: "LowGok/my-chef", private: false },
    pull_request: {
      head: {
        sha: "a".repeat(40),
        ref: "feat/native-mobile",
        repo: { id: 1454481532, full_name: "LowGok/my-chef" },
      },
      base: { ref: "main" },
    },
  };
  expect(input(event, "ios-simulator").commit).toBe("a".repeat(40));
  expect(input(event, "ios-device").commit).toBe("a".repeat(40));
  const installed = { ...event, label: { name: "native-installed" } };
  expect(input(installed, "android").commit).toBe("a".repeat(40));
  expect(input(installed, "ios-simulator").commit).toBe("a".repeat(40));
  expect(() => input(installed, "ios-device")).toThrow();
  for (const [platform, other] of [
    ["android", "ios-simulator"],
    ["ios-simulator", "android"],
  ]) {
    const retry = { ...event, label: { name: `native-installed-${platform}` } };
    expect(input(retry, platform).commit).toBe("a".repeat(40));
    expect(() => input(retry, other)).toThrow();
    expect(() => input(retry, "ios-device")).toThrow();
  }
  const archive = { ...event, label: { name: "native-iphone-archive" } };
  expect(() => input(archive, "ios-device")).toThrow();
  expect(() => input(archive, "ios-simulator")).toThrow();
  for (const changed of [
    { ...event, number: 3 },
    { ...event, repository: { ...event.repository, id: 1 } },
    { ...event, sender: { login: "someone-else" } },
    { ...event, repository: { ...event.repository, private: true } },
    { ...event, label: { name: "other" } },
    { ...event, action: "opened" },
    {
      ...event,
      pull_request: {
        ...event.pull_request,
        head: { ...event.pull_request.head, ref: "main" },
      },
    },
  ])
    expect(() => input(changed, "android")).toThrow();
  expect(() => input(event, "testflight")).toThrow();
  expect(() => input(event, "android", "")).toThrow();
});

test("reminder fixtures require their own owner-labelled public PR and cannot sign or archive", () => {
  const event = {
    action: "labeled", number: 12, sender: { login: "LowGok" },
    label: { name: "native-reminder-fixture" },
    repository: { id: 1454481532, full_name: "LowGok/my-chef", private: false },
    pull_request: {
      base: { ref: "main" },
      head: { sha: "c".repeat(40), ref: "feat/weekly-reminders",
        repo: { id: 1454481532, full_name: "LowGok/my-chef" } },
    },
  };
  for (const platform of ["android", "ios-simulator"]) {
    expect(compileInputs(event, platform, "2", "12")).toMatchObject({
      installed: true, commit: "c".repeat(40),
    });
  }
  expect(() => compileInputs(event, "ios-device", "2", "12")).toThrow();
  expect(() => compileInputs(event, "android", "12", "2")).toThrow();
  expect(() => compileInputs({ ...event, label: { name: "native-compile" } }, "android", "12", "12")).toThrow();
  expect(() => compileInputs({ ...event, sender: { login: "contributor" } }, "android", "2", "12")).toThrow();
});

test("compile-only plans build without executing tests, emulators or distribution", () => {
  const ios = compilePlan("ios-simulator", false);
  expect(ios).toContain("CODE_SIGNING_ALLOWED=NO");
  const device = compilePlan("ios-device", false);
  expect(device).toContain("iphoneos");
  expect(device).toContain("generic/platform=iOS");
  expect(device).toContain("CODE_SIGNING_ALLOWED=NO");
  const bootstrap = compilePlan("android", true);
  expect(bootstrap).toContain("--write-locks");
  expect(bootstrap).toContain("--write-verification-metadata");
  const locked = compilePlan("android", false);
  expect(locked).toContain("--dependency-verification=strict");
  expect(locked).not.toContain("--write-locks");
  expect([...ios, ...bootstrap, ...locked].join(" ")).not.toMatch(
    /testDebug|lintDebug|connectedAndroid|simctl|emulator|installDebug|exportArchive|upload|publish|allowProvisioningUpdates/,
  );
});

test("the installed simulator links fixture entitlements without enabling device signing", () => {
  const entitlements = "/tmp/mychef-sim/keychain.plist";
  expect(compilePlan("ios-simulator", false, entitlements)).toContain(
    `MYCHEF_SIMULATOR_LDFLAGS=-Wl,-sectcreate,__TEXT,__entitlements,${entitlements}`,
  );
  expect(compilePlan("ios-simulator", false, entitlements)).toContain(
    "CODE_SIGNING_ALLOWED=NO",
  );
  expect(() => compilePlan("ios-device", false, entitlements)).toThrow();
  expect(() => compilePlan("android", false, entitlements)).toThrow();
});

test("the billing simulator build switch cannot enable a device or an ordinary build", () => {
  const path = "/tmp/mychef-sim/keychain.plist";
  const run = compilePlan("ios-simulator", false, path, "preview", true);
  expect(run.join(" ")).toContain("SWIFT_ACTIVE_COMPILATION_CONDITIONS=$(inherited) MYCHEF_BILLING_SIMULATOR");
  expect(compilePlan("ios-simulator", false, path).join(" ")).not.toContain("MYCHEF_BILLING_SIMULATOR");
  expect(() => compilePlan("ios-simulator", false, undefined, "preview", true)).toThrow();
  expect(() => compilePlan("ios-simulator", false, path, "app", true)).toThrow();
  expect(() => compilePlan("ios-device", false, undefined, "preview", true)).toThrow();
  expect(() => compilePlan("android", false, undefined, "preview", true)).toThrow();
});

test("the next private candidate uses build 2 on every native platform", () => {
  for (const platform of ["ios-device", "ios-simulator"] as const) {
    const plan = compilePlan(platform, false);
    expect(plan).toContain("MARKETING_VERSION=0.1.0");
    expect(plan).toContain("CURRENT_PROJECT_VERSION=2");
    expect(plan).toContain("CODE_SIGNING_ALLOWED=NO");
  }
  const android = compilePlan("android", false);
  expect(android).toContain("-PmychefVersionName=0.1.0");
  expect(android).toContain("-PmychefVersionCode=2");
});

test("compiler diagnostics omit credentials, proofs and account paths", () => {
  const secret = "a".repeat(64);
  const value = sanitizeCompilerLog(
    `Swift error: missing argument\nAuthorization: Bearer ${secret}\n/app/reset-password#${"b".repeat(43)}\n/Users/runner/private-file\n`,
  );
  expect(value).toContain("Swift error: missing argument");
  expect(value).not.toContain(secret);
  expect(value).not.toContain("b".repeat(43));
  expect(value).not.toContain("/Users/runner");
});
test("hosted build input cannot select a public origin, another source or a store operation", () => {
  const env = {
    NATIVE_PLATFORM: "ios-simulator",
    NATIVE_COMMIT: "a".repeat(40),
    NATIVE_ORIGIN: "https://localhost:8977",
    NATIVE_BUILD_FACTS: "{}",
  };
  expect(() => hostedInputs(env)).toThrow();
  for (const change of [
    { NATIVE_COMMIT: "main" },
    { NATIVE_COMMIT: "a".repeat(40) + "; echo secret" },
    { NATIVE_ORIGIN: "https://gkldevelopment.com" },
    { NATIVE_PLATFORM: "testflight" },
  ])
    expect(() => hostedInputs({ ...env, ...change })).toThrow();
});
test("native compile plans disable iOS signing and never upload or invite testers", () => {
  const ios = nativeBuildPlan("ios-simulator", { version: "0.1.0", build: 7 });
  expect(ios).toContain("CODE_SIGNING_ALLOWED=NO");
  expect(ios).toContain("CURRENT_PROJECT_VERSION=7");
  expect(ios).toContain("-disableAutomaticPackageResolution");
  const android = nativeBuildPlan("android", { version: "0.1.0", build: 7 });
  expect(android).toContain("--dependency-verification=strict");
  expect(android).toContain("assembleDebug");
  expect([...ios, ...android].join(" ")).not.toMatch(
    /allowProvisioningUpdates|exportArchive|altool|fastlane|upload|publish|write-locks/,
  );
});
test("copied assets must match all reviewed bytes and contain only the two empty Cordova shims as extras", async () => {
  const root = await mkdtemp(join(tmpdir(), "mychef-native-copied-"));
  try {
    await mkdir(join(root, "assets"));
    await writeFile(join(root, "index.html"), "MyChef");
    await writeFile(join(root, "cordova.js"), "");
    await writeFile(join(root, "cordova_plugins.js"), "");
    const sha = Bun.CryptoHasher.hash("sha256", "MyChef", "hex");
    const inventory = [{ path: "index.html", sha256: sha, bytes: 6 }];
    await verifyCopiedNativeAssets(root, inventory);
    await writeFile(join(root, "cordova.js"), "remote code");
    await expect(verifyCopiedNativeAssets(root, inventory)).rejects.toThrow();
    await writeFile(join(root, "cordova.js"), "");
    await writeFile(join(root, "unreviewed.js"), "extra");
    await expect(verifyCopiedNativeAssets(root, inventory)).rejects.toThrow();
    await rm(join(root, "unreviewed.js"));
    await writeFile(join(root, "index.html"), "changed");
    await expect(verifyCopiedNativeAssets(root, inventory)).rejects.toThrow();
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("subscription fixture compilation is bound to its own public PR and simulator platforms", () => {
  const event = {
    action: "labeled",
    number: 41,
    sender: { login: "LowGok" },
    label: { name: "native-subscription-fixture" },
    repository: { id: 1454481532, full_name: "LowGok/my-chef", private: false },
    pull_request: {
      number: 41,
      head: {
        sha: "d".repeat(40),
        ref: "feat/subscription-billing",
        repo: { id: 1454481532, full_name: "LowGok/my-chef" },
      },
      base: { ref: "main" },
    },
  };
  const input = (value: unknown, platform = "android", configuredPR = "41") =>
    compileInputs(value, platform, "41", "41", undefined, "preview", configuredPR);
  for (const platform of ["android", "ios-simulator"] as const) {
    expect(input(event, platform)).toEqual({ platform, commit: "d".repeat(40), identityLane: "preview", installed: true });
  }
  expect(() => input(event, "ios-device")).toThrow();
  expect(() => input(event, "android", "")).toThrow();
  expect(() => input(event, "android", "42")).toThrow();
  for (const changed of [
    { ...event, action: "synchronize" },
    { ...event, sender: { login: "another-owner" } },
    { ...event, label: { name: "native-installed" } },
    { ...event, label: { name: "native-reminder-fixture" } },
    { ...event, label: { name: "native-iphone-archive" } },
    { ...event, repository: { ...event.repository, private: true } },
    { ...event, pull_request: { ...event.pull_request, number: 42 } },
    { ...event, pull_request: { ...event.pull_request, base: { ref: "other" } } },
    { ...event, pull_request: { ...event.pull_request, head: { ...event.pull_request.head, sha: "main" } } },
    { ...event, pull_request: { ...event.pull_request, head: { ...event.pull_request.head, repo: { id: 1, full_name: "fork/my-chef" } } } },
  ]) {
    expect(() => input(changed)).toThrow();
  }
  expect(() => compileInputs(event, "android", "41", "41", undefined, "app", "41")).toThrow();
});

test("identity verification is public, owner-labelled, exact-PR and explicit-lane only",()=>{
 const event={action:"labeled",number:44,sender:{login:"LowGok"},label:{name:"native-identity-compile"},repository:{id:1454481532,full_name:"LowGok/my-chef",private:false},pull_request:{base:{ref:"main"},head:{sha:"a".repeat(40),ref:"feat/native-app-identity",repo:{id:1454481532,full_name:"LowGok/my-chef"}}}};
 for(const lane of ["preview","app"]){
  for(const platform of ["android","ios-simulator","ios-device"]){
   expect(compileInputs(event,platform,"2","11","44",lane)).toMatchObject({identityLane:lane,installed:false});
  }
  const installed={...event,label:{name:"native-identity-installed"}};
  expect(compileInputs(installed,"android","2","11","44",lane).installed).toBe(true);
  expect(compileInputs(installed,"ios-simulator","2","11","44",lane).installed).toBe(true);
  expect(()=>compileInputs(installed,"ios-device","2","11","44",lane)).toThrow();
  const androidOnly = {...event, label:{name:"native-identity-installed-android"}};
  expect(compileInputs(androidOnly,"android","2","11","44",lane)).toMatchObject({identityLane:lane,installed:true});
  expect(()=>compileInputs(androidOnly,"ios-simulator","2","11","44",lane)).toThrow();
  expect(()=>compileInputs(androidOnly,"android","2","11","45",lane)).toThrow();
 }
 for(const lane of [undefined,"other",""])expect(()=>compileInputs(event,"android","2","11","44",lane)).toThrow();
 expect(()=>compileInputs(event,"android","2","11","45","app")).toThrow();
 expect(()=>compileInputs({...event,repository:{...event.repository,private:true}},"android","2","11","44","app")).toThrow();
 expect(()=>compileInputs({...event,sender:{login:"another-user"}},"android","2","11","44","app")).toThrow();
 const legacy={...event,label:{name:"native-compile"},number:2,pull_request:{...event.pull_request,head:{...event.pull_request.head,ref:"feat/native-mobile"}}};
 expect(()=>compileInputs(legacy,"android","2","11","44","app")).toThrow();
});

test("compiled artifact metadata must match the selected identity, version and actual activity",()=>{
 const version={version:"0.1.0",build:2};
 for(const [lane,appId] of [["preview","com.gkldevelopment.mychef.preview"],["app","dev.mychef.app"]] as const){
  const android=`package: name='${appId}' versionCode='2' versionName='0.1.0' platformBuildVersionName='17'
launchable-activity: name='com.gkldevelopment.mychef.preview.MainActivity' label='MyChef' icon='res/mipmap/icon.png'
application-label:'${lane==="app"?"MyChef":"MyChef Preview"}'
`;
  expect(verifyCompiledIdentity("android",android,lane,version)).toBe(appId);
  expect(()=>verifyCompiledIdentity("android",android.replace(/application-label:[^\n]+/,"application-label:'Wrong name'"),lane,version)).toThrow();
  const ios=JSON.stringify({CFBundleIdentifier:appId,CFBundleShortVersionString:"0.1.0",CFBundleVersion:"2",CFBundleDisplayName:lane==="app"?"MyChef":"MyChef Preview"});
  expect(verifyCompiledIdentity("ios-device",ios,lane,version)).toBe(appId);
  expect(()=>verifyCompiledIdentity("ios-device",JSON.stringify({...JSON.parse(ios),CFBundleDisplayName:"Wrong name"}),lane,version)).toThrow();
  expect(()=>verifyCompiledIdentity("android",android,lane==="app"?"preview":"app",version)).toThrow();
  expect(()=>verifyCompiledIdentity("ios-simulator",ios,lane,{...version,build:3})).toThrow();
  expect(()=>verifyCompiledIdentity("android",android.replace("com.gkldevelopment.mychef.preview.MainActivity","dev.mychef.app.MainActivity"),lane,version)).toThrow();
 }
});

test("hosted inputs carry an explicit app lane without changing its private environment",()=>{
 const now=Math.floor(Date.now()/1000),commit="a".repeat(40),hash="b".repeat(64);
 const facts={candidate:{identityLane:"app",appId:"dev.mychef.app",sourceCommit:commit,bundleSha256:hash,dependenciesSha256:hash,version:"0.1.0",build:2,environment:"preview"},approval:{operation:"unsigned-build",identityLane:"app",appId:"dev.mychef.app",sourceCommit:commit,bundleSha256:hash,expiresUnix:now+100},capacity:{verifiedAtUnix:now,expiresUnix:now+100,includedComputeRemainingUSD:10,estimatedComputeUSD:1,artifactStorageRemainingBytes:1000000,estimatedArtifactBytes:10000,paidOveragesDisabled:true,standardRunner:true}};
 const env={NATIVE_PLATFORM:"android",NATIVE_COMMIT:commit,NATIVE_ORIGIN:"https://localhost:8977",NATIVE_IDENTITY_LANE:"app",NATIVE_BUILD_FACTS:JSON.stringify(facts)};
 expect(hostedInputs(env)).toMatchObject({identityLane:"app",origin:"https://localhost:8977"});
 expect(()=>hostedInputs({...env,NATIVE_IDENTITY_LANE:"preview"})).toThrow();
});
