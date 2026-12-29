import { appendFileSync, readFileSync } from "node:fs";
import { resolve } from "node:path";

const repository = "LowGok/my-chef";
const repositoryId = 1454481532;
const ownerId = 96194378;
const renovateId = 29139614;
const shaPattern = /^[a-f0-9]{40}$/;
const dependencyFields = ["dependencies", "devDependencies", "optionalDependencies", "peerDependencies"] as const;
type Platform = "android" | "ios-simulator";
type Revision = { number: number; head: string; commit: string };
type Merge = Revision & { base: string; platforms: Platform[] };
type WebInputs = { manifest: string; lock: string };
type Fields = Record<string, unknown>;

function fields(value: unknown): Fields | undefined {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return;
  return value as Fields;
}

function sha(value: unknown): value is string {
  return typeof value === "string" && shaPattern.test(value);
}

export function dependencyRevision(
  value: unknown,
  env: Record<string, string | undefined>,
): Revision | null {
  if (env.GITHUB_EVENT_NAME !== "pull_request" || env.GITHUB_REPOSITORY !== repository)
    return null;

  const event = fields(value);
  const target = fields(event?.repository);
  if (target?.id !== repositoryId || target.full_name !== repository || target.private !== false)
    return null;

  const action = event?.action;
  if (action === "edited") {
    const priorBase = fields(fields(fields(event?.changes)?.base)?.ref)?.from;
    if (typeof priorBase !== "string" || priorBase === "main") return null;
  } else if (action !== "opened" && action !== "reopened" && action !== "synchronize") {
    return null;
  }

  const pr = fields(event?.pull_request);
  const head = fields(pr?.head);
  const headRepo = fields(head?.repo);
  if (fields(pr?.base)?.ref !== "main" || headRepo?.id !== repositoryId || headRepo.full_name !== repository)
    return null;

  const author = fields(pr?.user)?.id;
  const renovate = author === renovateId && typeof head?.ref === "string" && head.ref.startsWith("renovate/");
  const ownerOptIn = author === ownerId && typeof pr?.title === "string" && pr.title.startsWith("[native-deps] ");
  if (!renovate && !ownerOptIn) return null;

  const number = pr?.number;
  const commit = env.GITHUB_SHA;
  if (typeof number !== "number" || !Number.isSafeInteger(number) || number < 1 ||
      env.GITHUB_REF !== `refs/pull/${number}/merge` || !sha(commit) || !sha(head?.sha))
    throw new Error("Invalid native dependency PR revision.");
  return { number, head: head.sha, commit };
}

function requiredFields(value: unknown): Fields {
  const result = fields(value);
  if (!result) throw new Error("Invalid web dependency metadata.");
  return result;
}

function fieldDependencies(source: Fields, key: string): Fields {
  return source[key] === undefined ? {} : requiredFields(source[key]);
}

function capacitorDeclarations(source: Fields) {
  return dependencyFields.flatMap((field) =>
    Object.entries(fieldDependencies(source, field))
      .filter(([name]) => name.startsWith("@capacitor/"))
      .map(([name, version]) => {
        if (typeof version !== "string") throw new Error("Invalid Capacitor dependency declaration.");
        return { field, name, version };
      }),
  ).sort((a, b) => a.field.localeCompare(b.field) || a.name.localeCompare(b.name));
}

function stableJson(value: unknown): string {
  return JSON.stringify(value, (_key, item: unknown) => {
    const object = fields(item);
    return object ? Object.fromEntries(Object.keys(object).sort().map((key) => [key, object[key]])) : item;
  });
}

function resolvePackage(packages: Fields, name: string, parent: string) {
  for (let ancestor = parent; ancestor; ancestor = ancestor.replace(/(?:^|\/)(?:@[^/]+\/)?[^/]+$/, "")) {
    const nested = `${ancestor}/${name}`;
    if (Object.hasOwn(packages, nested)) return nested;
  }
  if (Object.hasOwn(packages, name)) return name;
}

function capacitorFingerprint(inputs: WebInputs) {
  const manifest: unknown = JSON.parse(inputs.manifest);
  const lock = requiredFields(Bun.JSONC.parse(inputs.lock));
  const workspace = requiredFields(requiredFields(lock.workspaces)[""]);
  const packages = requiredFields(lock.packages);
  const declarations = capacitorDeclarations(requiredFields(manifest));
  const lockedDeclarations = capacitorDeclarations(workspace);
  const resolved = new Map<string, unknown[]>();

  function visit(name: string, parent: string, optional: boolean) {
    if (!/^(?:@[a-zA-Z0-9._~-]+\/)?[a-zA-Z0-9._~-]+$/.test(name))
      throw new Error("Invalid package name in the Capacitor lock graph.");
    const key = resolvePackage(packages, name, parent);
    if (!key) {
      if (optional) return;
      throw new Error("Missing required package in the Capacitor lock graph.");
    }
    if (resolved.has(key)) return;
    const entry = packages[key];
    if (!Array.isArray(entry) || typeof entry[0] !== "string")
      throw new Error("Invalid entry in the Capacitor lock graph.");
    resolved.set(key, entry);
    const metadata = requiredFields(entry[2]);
    const optionalPeers = metadata.optionalPeers ?? [];
    if (!Array.isArray(optionalPeers) || optionalPeers.some((peer) => typeof peer !== "string"))
      throw new Error("Invalid optional peers in the Capacitor lock graph.");
    for (const field of ["dependencies", "optionalDependencies", "peerDependencies"] as const) {
      for (const dependency of Object.keys(fieldDependencies(metadata, field))) {
        const optional = field === "optionalDependencies" ||
          (field === "peerDependencies" && optionalPeers.includes(dependency));
        visit(dependency, key, optional);
      }
    }
  }

  for (const { name, field } of lockedDeclarations)
    visit(name, "", field === "optionalDependencies");
  return stableJson({ declarations, lockedDeclarations, resolved: [...resolved.entries()].sort() });
}

export function webCapacitorChanged(before: WebInputs, after: WebInputs): boolean {
  return capacitorFingerprint(before) !== capacitorFingerprint(after);
}

function androidInput(path: string): boolean {
  if (!path.startsWith("mobile/android/")) return false;
  return /(?:^|\/)(?:gradlew(?:\.bat)?|gradle\.properties|gradle-wrapper\.(?:jar|properties)|verification-metadata\.xml|verification-keyring\.(?:gpg|keys))$/.test(path) ||
    /\.(?:gradle(?:\.kts)?|lockfile|toml)$/.test(path);
}

function iosInput(path: string): boolean {
  return path.startsWith("mobile/ios/") &&
    /(?:^|\/)(?:Package(?:@swift-[^/]+)?\.swift|Package\.resolved|Podfile(?:\.lock)?|project\.pbxproj)$|\.(?:podspec(?:\.json)?|xcconfig)$/.test(path);
}

export function dependencyPlatforms(paths: string[], webCapacitor = false): Platform[] {
  const shared = webCapacitor || paths.some((path) => path === "mobile/package.json" || path === "mobile/bun.lock");
  const platforms: Platform[] = [];
  if (shared || paths.some(androidInput)) platforms.push("android");
  if (shared || paths.some(iosInput)) platforms.push("ios-simulator");
  return platforms;
}

export function inspectDependencyMerge(root: string, revision: Revision): Merge {
  function git(...args: string[]) {
    const result = Bun.spawnSync(["git", ...args], { cwd: root, stdout: "pipe", stderr: "pipe" });
    if (result.exitCode !== 0) throw new Error("Unable to read the native dependency merge input.");
    return result.stdout.toString();
  }

  const parents = git("rev-list", "--parents", "--max-count=1", "HEAD").trim().split(" ");
  const [commit, base, head] = parents;
  if (parents.length !== 3 || commit !== revision.commit || head !== revision.head || !sha(base))
    throw new Error("Checkout does not match the native dependency PR merge.");
  // A rename appears as an addition and deletion, so both relevant paths participate.
  const paths = git("diff", "--name-only", "--no-renames", "-z", base, commit, "--").split("\0");
  const webInputs = (ref: string) => ({
    manifest: git("show", `${ref}:web/package.json`),
    lock: git("show", `${ref}:web/bun.lock`),
  });
  const webChanged = paths.includes("web/package.json") || paths.includes("web/bun.lock");
  const webCapacitor = webChanged && webCapacitorChanged(webInputs(base), webInputs(commit));
  return { ...revision, base, platforms: dependencyPlatforms(paths, webCapacitor) };
}

export function readDependencyMerge(root: string, env: Record<string, string | undefined>): Merge | null {
  if (!env.GITHUB_EVENT_PATH) throw new Error("Missing native dependency PR event.");
  const event: unknown = JSON.parse(readFileSync(env.GITHUB_EVENT_PATH, "utf8"));
  const revision = dependencyRevision(event, env);
  return revision ? inspectDependencyMerge(root, revision) : null;
}

if (import.meta.main) {
  try {
    const output = process.env.GITHUB_OUTPUT;
    if (!output) throw new Error("Missing native dependency check output path.");
    const merge = readDependencyMerge(resolve(import.meta.dir, ".."), process.env);
    const platforms = merge?.platforms ?? [];
    console.log(merge ? JSON.stringify(merge) : "PR is outside native dependency checks.");
    appendFileSync(output, `platforms=${JSON.stringify(platforms)}\n`);
  } catch (error) {
    console.error(error instanceof Error ? error.message : "Native dependency selection failed.");
    process.exitCode = 1;
  }
}
