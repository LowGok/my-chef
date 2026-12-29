import {
  dependencyPlatforms,
  dependencyRevision,
  inspectDependencyMerge,
  webCapacitorChanged,
} from "./native-dependency-check";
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
  dependencyCompilePlan,
  supportedAndroidCompiler,
  sanitizeCompilerLog,
  verifyDependencyCompilerOutput,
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

test("dependency PR paths select only the affected native platforms", () => {
  const cases: [string, string[], ReturnType<typeof dependencyPlatforms>][] = [
    ["#5", ["Dockerfile"], []],
    ["#6", [".github/workflows/delivery.yml"], []],
    ["#9", ["mobile/ios/App/CapApp-SPM/Package.swift",
      "mobile/ios/App/App.xcodeproj/project.xcworkspace/xcshareddata/swiftpm/Package.resolved"], ["ios-simulator"]],
    ["#12", ["mobile/bun.lock", "mobile/package.json", "web/bun.lock", "web/package.json"], ["android", "ios-simulator"]],
    ["#13", ["go.mod", "go.sum"], []],
    ["#16", ["web/bun.lock", "web/package.json"], []],
    ["#17", ["mobile/android/gradle/wrapper/gradle-wrapper.properties"], ["android"]],
    ["#19", ["mobile/android/variables.gradle"], ["android"]],
    ["#20", ["mobile/android/build.gradle", "mobile/android/capacitor-cordova-android-plugins/build.gradle"], ["android"]],
    ["#47", ["Dockerfile"], []],
    ["web source", ["web/src/native-runtime.ts"], []],
    ["both", ["mobile/android/gradle/verification-metadata.xml", "mobile/ios/App/App.xcodeproj/project.pbxproj"], ["android", "ios-simulator"]],
  ];
  for (const [label, files, expected] of cases)
    expect(dependencyPlatforms(files), label).toEqual(expected);
  expect(dependencyPlatforms(["web/package.json"], true)).toEqual(["android", "ios-simulator"]);
  expect(dependencyPlatforms(["web/bun.lock"], true)).toEqual(["android", "ios-simulator"]);
});

function webDependencyFixture(version = "8.6.0", tslib = "2.8.1", formatter = "3.9.10") {
  return {
    manifest: JSON.stringify({ dependencies: { "@capacitor/core": version }, devDependencies: { prettier: formatter } }),
    lock: JSON.stringify({
      workspaces: { "": { dependencies: { "@capacitor/core": "8.6.0" }, devDependencies: { prettier: formatter } } },
      packages: {
        "@capacitor/core": ["@capacitor/core@8.6.0", "", { dependencies: { tslib: "^2.1.0" } }, "integrity"],
        tslib: [`tslib@${tslib}`, "", {}, "integrity"],
        prettier: [`prettier@${formatter}`, "", {}, "integrity"],
      },
    }),
  };
}

test("web declarations and reachable lock entries select Capacitor builds independently", () => {
  const base = webDependencyFixture();
  const declaration = webDependencyFixture("8.6.3");
  const resolved = webDependencyFixture("8.6.0", "2.8.2");
  const prettier = webDependencyFixture("8.6.0", "2.8.1", "3.10.2");
  expect(declaration.lock).toBe(base.lock);
  expect(resolved.manifest).toBe(base.manifest);
  expect(dependencyPlatforms(["web/package.json"], webCapacitorChanged(base, declaration))).toEqual(["android", "ios-simulator"]);
  expect(dependencyPlatforms(["web/bun.lock"], webCapacitorChanged(base, resolved))).toEqual(["android", "ios-simulator"]);
  expect(webCapacitorChanged(base, prettier)).toBe(false);
  expect(() => webCapacitorChanged(base, { ...prettier, lock: "{" })).toThrow();
  expect(() => webCapacitorChanged(base, { ...prettier, lock: '{"packages":{}}' })).toThrow();
  const invalid = { ...base, lock: base.lock.replace('"tslib":"^2.1.0"', '"tslib/":"^2.1.0"') };
  expect(() => webCapacitorChanged(base, invalid)).toThrow("Invalid package name");
});

const publicRepo = { id: 1454481532, full_name: "LowGok/my-chef", private: false };

function dependencyPayload(head: string, branch = "renovate/gradle", author = 29139614, title = "Update Gradle") {
  return {
    action: "opened",
    repository: publicRepo,
    pull_request: {
      number: 17,
      title,
      user: { id: author },
      head: { sha: head, ref: branch, repo: publicRepo },
      base: { ref: "main", sha: "1".repeat(40) },
    },
  };
}

test("dependency workflow admits only the bot and explicit owner opt-in actions", () => {
  const event = dependencyPayload("a".repeat(40));
  const env = {
    GITHUB_EVENT_NAME: "pull_request",
    GITHUB_REPOSITORY: publicRepo.full_name,
    GITHUB_SHA: "c".repeat(40),
    GITHUB_REF: "refs/pull/17/merge",
  };
  expect(dependencyRevision(event, env)).toEqual({
    number: 17, head: "a".repeat(40), commit: "c".repeat(40),
  });
  const pr = event.pull_request;
  const ownerDraft = dependencyPayload(pr.head.sha, "ci/native-dependency-verification", 96194378, "[native-deps] Verify selected native dependencies");
  expect(dependencyRevision(ownerDraft, env)?.head).toBe(pr.head.sha);
  expect(dependencyRevision({ ...event, action: "synchronize" }, env)?.head).toBe(pr.head.sha);
  expect(dependencyRevision({ ...event, action: "reopened" }, env)?.head).toBe(pr.head.sha);
  expect(dependencyRevision({ ...event, action: "edited", changes: { base: { ref: { from: "next" } } } }, env)?.head).toBe(pr.head.sha);
  expect(dependencyRevision({ ...ownerDraft, action: "edited", changes: { title: { from: "Verify selected native dependencies" } } }, env)).toBeNull();
  expect(dependencyRevision(dependencyPayload(pr.head.sha, "feat/native-app-identity", 96194378, "Prepare MyChef native app identity beside Preview"), env)).toBeNull();
  expect(dependencyRevision(dependencyPayload(pr.head.sha, "feat/subscription-billing", 96194378, "Add native Premium subscription checkout and restore"), env)).toBeNull();
  expect(dependencyRevision(dependencyPayload(pr.head.sha, "renovate/fake", 1, "[native-deps] Impersonator"), env)).toBeNull();
  expect(dependencyRevision({ ...event, pull_request: { ...pr, head: { ...pr.head, repo: { ...publicRepo, id: 1 } } } }, env)).toBeNull();
  expect(dependencyRevision({ ...event, repository: { ...publicRepo, private: true } }, env)).toBeNull();
  expect(dependencyRevision(event, { ...env, GITHUB_EVENT_NAME: "pull_request_target" })).toBeNull();
  expect(() => dependencyRevision(event, { ...env, GITHUB_SHA: "refs/heads/main" })).toThrow();
  expect(() => dependencyRevision(event, { ...env, GITHUB_REF: "refs/pull/18/merge" })).toThrow();
});

test("dependency selection compares GitHub's merge to the verified first parent", async () => {
  const root = await mkdtemp(join(tmpdir(), "mychef-dependency-merge-"));
  function git(...args: string[]) {
    const result = Bun.spawnSync(["git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", ...args], { cwd: root });
    if (result.exitCode !== 0) throw new Error(result.stderr.toString());
    return result.stdout.toString().trim();
  }
  async function file(path: string, content: string) {
    await mkdir(join(root, path, ".."), { recursive: true });
    await writeFile(join(root, path), content);
  }
  try {
    git("init", "--initial-branch=main");
    await file("mobile/android/variables.gradle", "appcompat = '1'");
    await file("mobile/ios/App/Package.swift", "let version = 1");
    git("add", ".");
    git("commit", "-m", "original main");
    const oldBase = git("rev-parse", "HEAD");
    git("switch", "-c", "renovate/gradle");
    git("rm", "mobile/android/variables.gradle");
    git("mv", "mobile/ios/App/Package.swift", "archived-package.txt");
    git("commit", "-m", "remove and rename native files");
    const head = git("rev-parse", "HEAD");
    git("switch", "main");
    await file("scripts/native-dependency-check.ts", await Bun.file(join(import.meta.dir, "native-dependency-check.ts")).text());
    git("add", ".");
    git("commit", "-m", "add verifier on main only");
    const base = git("rev-parse", "HEAD");
    git("merge", "--no-ff", "renovate/gradle", "-m", "merge candidate");
    const commit = git("rev-parse", "HEAD");
    const revision = { number: 17, head, commit };
    expect(inspectDependencyMerge(root, revision)).toEqual({
      ...revision, base, platforms: ["android", "ios-simulator"],
    });
    expect(() => inspectDependencyMerge(root, { ...revision, head: oldBase })).toThrow();
    expect(() => inspectDependencyMerge(root, { ...revision, commit: "f".repeat(40) })).toThrow();

    const eventPath = join(root, "event.json");
    const resultPath = join(root, "result.txt");
    const payload = dependencyPayload(head);
    payload.pull_request.base.sha = oldBase;
    const run = () => Bun.spawnSync([process.execPath, "scripts/native-dependency-check.ts"], {
      cwd: root,
      env: {
        PATH: process.env.PATH,
        GITHUB_EVENT_NAME: "pull_request",
        GITHUB_REPOSITORY: publicRepo.full_name,
        GITHUB_REF: "refs/pull/17/merge",
        GITHUB_SHA: commit,
        GITHUB_EVENT_PATH: eventPath,
        GITHUB_OUTPUT: resultPath,
      },
    });
    await writeFile(eventPath, JSON.stringify(payload));
    const valid = run();
    expect(valid.exitCode).toBe(0);
    expect(JSON.parse(valid.stdout.toString())).toMatchObject({ base, head, commit });
    expect(await Bun.file(resultPath).text()).toBe('platforms=["android","ios-simulator"]\n');
    payload.pull_request.head.sha = oldBase;
    await writeFile(eventPath, JSON.stringify(payload));
    const invalid = run();
    expect(invalid.exitCode).toBe(1);
    expect(invalid.stderr.toString()).toContain("Checkout does not match");
    expect(await Bun.file(resultPath).text()).toBe('platforms=["android","ios-simulator"]\n');
  } finally {
    await rm(root, { recursive: true, force: true });
  }
});

test("dependency compiler checks locked inputs without installing, packaging or signing", () => {
  const android = dependencyCompilePlan("android", true);
  expect(android).toContain("--dependency-verification=strict");
  expect(android[android.indexOf("--init-script") + 1]).toBe(
    resolve(import.meta.dir, "native-dependency-unsigned.init.gradle"),
  );
  expect(compilePlan("android", false)).not.toContain("--init-script");
  expect(android).toContain("-PmychefIdentityLane=preview");
  expect(android).toContain(":app:compileDebugSources");
  expect(android).toContain(":app:checkDebugAarMetadata");
  expect(android.join(" ")).not.toMatch(/--write-locks|--write-verification|assemble|:app:packageDebug|installDebug/);
  expect(() => dependencyCompilePlan("android", false)).toThrow();
  expect(() => dependencyCompilePlan("ios-device", true)).toThrow();
  expect(dependencyCompilePlan("ios-simulator", false)).toContain("CODE_SIGNING_ALLOWED=NO");
  expect(dependencyCompilePlan("ios-simulator", false)).toContain("-onlyUsePackageVersionsFromResolvedFile");

  const compiledTasks = "> Task :app:checkDebugAarMetadata\n> Task :app:compileDebugSources\n";
  const hookMarker = "MYCHEF_NATIVE_DEPENDENCY_UNSIGNED_DEBUG";
  const successful = `${hookMarker}\n${compiledTasks}`;
  expect(() => verifyDependencyCompilerOutput("android", compiledTasks)).toThrow();
  expect(() => verifyDependencyCompilerOutput("android", `WRONG_${successful}`)).toThrow();
  expect(() => verifyDependencyCompilerOutput("android", `${hookMarker}\n${successful}`)).toThrow();
  expect(() => verifyDependencyCompilerOutput("android", successful)).not.toThrow();
  expect(() => verifyDependencyCompilerOutput("android", successful + "> Task :app:validateSigningDebug\n")).toThrow();
  expect(() => verifyDependencyCompilerOutput("android", successful + "> Task :app:packageDebug\n")).toThrow();
  expect(() => verifyDependencyCompilerOutput("android", "> Task :app:compileDebugSources\n")).toThrow();
  expect(() => verifyDependencyCompilerOutput("ios-simulator", "CodeSign /tmp/App.app\n")).toThrow();
});

test("dependency workflow fails independently and keeps the selected merge and credentials isolated", async () => {
  const build = await Bun.file(join(import.meta.dir, "../mobile/android/app/build.gradle")).text();
  expect(build).not.toContain("mychefUnsignedDependencyCompile");
  const source = await Bun.file(join(import.meta.dir, "../.github/workflows/native-dependency-compile.yml")).text();
  const workflow = Bun.YAML.parse(source) as {
    on: Record<string, { types: string[]; branches: string[] }>;
    permissions: Record<string, string>;
    concurrency: { group: string };
    jobs: Record<string, {
      if: string;
      needs?: string;
      strategy?: { "fail-fast": boolean; matrix: { platform: string } };
      steps: { uses?: string; run?: string; with?: Record<string, string | boolean | number> }[];
    }>;
  };
  expect(Object.keys(workflow.on)).toEqual(["pull_request"]);
  expect(workflow.on.pull_request.types).toEqual(["opened", "reopened", "synchronize", "edited"]);
  expect(workflow.on.pull_request.branches).toEqual(["main"]);
  expect(workflow.permissions).toEqual({ contents: "read" });
  expect(workflow.concurrency.group).toContain("github.event.pull_request.number");
  expect(workflow.concurrency.group).toContain("github.sha");
  expect(workflow.jobs.compile.needs).toBe("select");
  expect(workflow.jobs.compile.if).toContain("needs.select.outputs.platforms != '[]'");
  expect(workflow.jobs.compile.strategy?.["fail-fast"]).toBe(false);
  expect(workflow.jobs.compile.strategy?.matrix.platform).toContain("fromJSON(needs.select.outputs.platforms)");
  for (const job of Object.values(workflow.jobs)) {
    const checkout = job.steps[0];
    expect(checkout.uses).toMatch(/^actions\/checkout@[a-f0-9]{40}$/);
    expect(checkout.with).toEqual({
      ref: "${{ github.sha }}",
      "fetch-depth": 2,
      "persist-credentials": false,
    });
    for (const step of job.steps) {
      if (step.uses) expect(step.uses).toMatch(/@[a-f0-9]{40}$/);
      if (step.run) expect(step.run).not.toContain("|| true");
    }
  }
  expect(workflow.jobs.compile.steps.at(-1)?.run).toBe("bun scripts/mobile-compile.ts --dependency");
  expect(source).not.toMatch(/pull_request_target|secrets\.|id-token:|packages:|attestations:|environment:|upload-artifact|continue-on-error/);
});

test("custom Android Gradle version catalogs select Android only", () => {
  expect(dependencyPlatforms(["mobile/android/gradle/dependencies.toml"])).toEqual(["android"]);
});

test("Bun Capacitor optional peers may be absent and still count when installed", () => {
  function withOptionalPeer(input: ReturnType<typeof webDependencyFixture>, version?: string) {
    const lock = input.lock.replace(
      '"dependencies":{"tslib":"^2.1.0"}',
      '"dependencies":{"tslib":"^2.1.0"},"peerDependencies":{"optional-package":"^1"},"optionalPeers":["optional-package"]',
    );
    return {
      ...input,
      lock: version
        ? lock.replace('"packages":{', `"packages":{"optional-package":["optional-package@${version}","",{},"integrity"],`)
        : lock,
    };
  }
  const base = webDependencyFixture();
  const prettier = webDependencyFixture("8.6.0", "2.8.1", "3.10.2");
  expect(webCapacitorChanged(withOptionalPeer(base), withOptionalPeer(prettier))).toBe(false);
  expect(webCapacitorChanged(withOptionalPeer(base, "1.0.0"), withOptionalPeer(base, "1.1.0"))).toBe(true);
});

test("dependency Android compilation also admits its previously verified Java patch", () => {
  const prior = 'openjdk version "21.0.13" 2026-10-20 LTS';
  const hosted = [
    'openjdk version "21.0.13.1" 2026-11-17 LTS',
    "OpenJDK Runtime Environment Temurin-21.0.13.1+2 (build 21.0.13.1+2-LTS)",
  ].join("\n");
  expect(supportedAndroidCompiler(prior, false)).toBe(false);
  expect(supportedAndroidCompiler(prior, true)).toBe(true);
  for (const dependency of [true, false]) {
    expect(supportedAndroidCompiler(hosted, dependency)).toBe(true);
    expect(supportedAndroidCompiler(hosted.replaceAll("+2", "+20"), dependency)).toBe(false);
    expect(supportedAndroidCompiler(hosted.replaceAll("21.0.13.1", "21.0.13.10"), dependency)).toBe(false);
  }
  expect(supportedAndroidCompiler('openjdk version "21.0.14" 2027-01-19 LTS', true)).toBe(false);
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
