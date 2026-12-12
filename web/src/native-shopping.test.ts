import { afterEach, expect, test } from "bun:test";
import {
  openNativeShoppingStorage,
  type NativeShoppingBridge,
  type NativeShoppingSnapshot,
} from "./native-shopping";
import {
  setShoppingStorage,
  flushShoppingCache,
  rememberShoppingOwner,
  saveShoppingCache,
  loadShoppingCache,
  pendingShoppingWeeks,
  localShoppingSignOut,
  shoppingCacheEpoch,
  forgetShoppingDevice,
} from "./shopping-cache";
import type { Profile } from "./api";
import { createNativeTransport, type NativeBridge } from "./native-platform";
const originalWindow = globalThis.window;
afterEach(() => {
  setShoppingStorage(null);
  Object.defineProperty(globalThis, "window", {
    configurable: true,
    value: originalWindow,
  });
});
const profile: Profile = {
  id: "1",
  accountInstance: "a".repeat(32),
  email: "synthetic@example.test",
  username: "synthetic",
  firstName: "Synthetic",
  lastName: "Cook",
  birthdate: null,
  sex: null,
  preferences: {
    diet: [],
    allergens: [],
    dislikes: [],
    technique: [],
    effort: "",
  },
};
function packet(week = "2026-11-09", privateImports = false) {
  return {
    base: {
      week,
      revision: 1,
      sourceVersion: "fixture",
      privateImports,
      meals: [],
      items: [
        {
          id: "line",
          name: privateImports ? "PRIVATE_IMPORT_CANARY" : "Carrots",
          quantity: "1",
          unit: "piece",
          category: "Vegetables",
          state: "buy" as const,
          updated: false,
          manual: false,
          contributions: [],
        },
      ],
    },
    queue: [
      {
        key: "same-offline-operation",
        edit: { kind: "state" as const, id: "line", state: "basket" as const },
        before: {
          quantity: "1",
          state: "buy" as const,
          name: "Carrots",
          unit: "piece",
          manual: false,
        },
      },
    ],
  };
}
function fixture() {
  Object.defineProperty(globalThis, "window", {
    configurable: true,
    value: { dispatchEvent: () => true },
  });
  let stored: NativeShoppingSnapshot | null = null;
  let fail = false;
  let pending = false;
  let generation = crypto.randomUUID();
  const writes: (NativeShoppingSnapshot | null)[] = [];
  const bridge: NativeShoppingBridge = {
    async readShopping() {
      return { value: pending ? null : structuredClone(stored), generation };
    },
    async clearShopping() {
      if (pending) throw new Error("recovery pending");
      stored = null;
      generation = crypto.randomUUID();
      return { generation };
    },
    async writeShopping({ value, generation: expected }) {
      if (fail) throw new Error("private OS details");
      if (pending) throw new Error("recovery pending");
      if (expected !== generation) throw new Error("stale native write");
      stored = structuredClone(value);
      writes.push(structuredClone(value));
    },
  };
  return {
    bridge,
    async commit(input: {
      expected: NativeShoppingSnapshot | null;
      value: NativeShoppingSnapshot;
      generation: string;
    }) {
      if (JSON.stringify(input.expected) !== JSON.stringify(stored))
        throw new Error("public store changed before transfer");
      await bridge.writeShopping(input);
      pending = true;
      generation = crypto.randomUUID();
      return { generation };
    },
    async finish() {
      if (!pending) throw new Error("recovery has no committed state");
      pending = false;
      generation = crypto.randomUUID();
    },
    writes,
    stored: () => stored,
    fail: (value: boolean) => {
      fail = value;
    },
  };
}

function updateSnapshot(
  accountInstance = profile.accountInstance!,
  list = packet(),
): NativeShoppingSnapshot {
  const owner = { ...profile, accountInstance };
  return {
    version: 1,
    accountId: owner.id,
    accountInstance,
    payload: JSON.stringify({
      version: 1,
      entries: {
        "mychef.shopping.owner": JSON.stringify({
          profile: owner,
          week: list.base.week,
          verified: true,
        }),
        [`mychef.shopping.list.${owner.id}.${list.base.week}`]:
          JSON.stringify(list),
      },
    }),
  };
}

test("pilot update commits the queue and receipt before retirement and resumes after interruption", async () => {
  const os = fixture();
  const source = updateSnapshot();
  const receipt = "b".repeat(64);
  let attempts = 0;
  const recovery = {
    owner: {
      accountId: source.accountId,
      accountInstance: source.accountInstance,
    },
    source,
    receipt,
    assertCurrent() {},
    commit: os.commit,
    async retire(value: string) {
      expect(value).toBe(receipt);
      expect(JSON.parse(os.stored()!.payload).pilotRecovery).toBeUndefined();
      if (++attempts === 1)
        throw new Error("synthetic interruption after commit");
      await os.finish();
    },
  };
  await expect(
    openNativeShoppingStorage(os.bridge, recovery),
  ).rejects.toThrow();
  expect(os.writes).toHaveLength(1);
  expect((await os.bridge.readShopping()).value).toBeNull();
  const fallback = await openNativeShoppingStorage(os.bridge);
  expect(fallback.length).toBe(0);
  await expect(os.bridge.clearShopping()).rejects.toThrow("recovery pending");
  await expect(
    os.bridge.writeShopping(await os.bridge.readShopping()),
  ).rejects.toThrow("recovery pending");
  setShoppingStorage(
    await openNativeShoppingStorage(os.bridge, { ...recovery, source: null }),
  );
  expect(attempts).toBe(2);
  expect(os.writes).toHaveLength(1);
  expect(loadShoppingCache(profile.id, packet().base.week)?.queue).toEqual(
    packet().queue.map((operation) => ({
      ...operation,
      analyticsRevision: null,
    })),
  );
});

test("pilot update preserves current public state and deduplicates existing operation keys", async () => {
  const os = fixture();
  const { generation } = await os.bridge.readShopping();
  const existing = packet();
  existing.base.revision = 8;
  existing.queue.push({
    ...existing.queue[0],
    key: "already-queued-in-public",
  });
  await os.bridge.writeShopping({
    value: updateSnapshot(profile.accountInstance!, existing),
    generation,
  });
  const pilot = packet();
  pilot.queue.unshift({ ...pilot.queue[0], key: "pending-from-pilot" });
  const source = updateSnapshot(profile.accountInstance!, pilot);
  setShoppingStorage(
    await openNativeShoppingStorage(os.bridge, {
      owner: {
        accountId: source.accountId,
        accountInstance: source.accountInstance,
      },
      source,
      receipt: "b".repeat(64),
      assertCurrent() {},
      commit: os.commit,
      retire: os.finish,
    }),
  );
  const restored = loadShoppingCache(profile.id, existing.base.week)!;
  expect(restored.base.revision).toBe(8);
  expect(restored.queue.map((op) => op.key)).toEqual([
    "pending-from-pilot",
    "same-offline-operation",
    "already-queued-in-public",
  ]);
  saveShoppingCache(profile.id, existing.base.week, { ...restored, queue: [] });
  await flushShoppingCache();
  expect(JSON.parse(os.stored()!.payload).pilotRecovery).toBeUndefined();
});

test("a recreated account cannot transfer or retire a pilot vault", async () => {
  const os = fixture();
  const source = updateSnapshot();
  const storage = await openNativeShoppingStorage(os.bridge, {
    owner: { accountId: source.accountId, accountInstance: "f".repeat(32) },
    source,
    receipt: "b".repeat(64),
    assertCurrent() {},
    commit: os.commit,
    async retire() {
      throw new Error("unexpected retirement");
    },
  });
  expect(storage.length).toBe(0);
  expect(os.writes).toHaveLength(0);
});

test("a queue under the wrong embedded week fails before either vault changes", async () => {
  const os = fixture();
  const source = updateSnapshot();
  const contents = JSON.parse(source.payload);
  const key = `mychef.shopping.list.${source.accountId}.${packet().base.week}`;
  const list = JSON.parse(contents.entries[key]);
  list.base.week = "2026-11-16";
  contents.entries[key] = JSON.stringify(list);
  const malformed = { ...source, payload: JSON.stringify(contents) };
  await expect(
    openNativeShoppingStorage(os.bridge, {
      owner: {
        accountId: source.accountId,
        accountInstance: source.accountInstance,
      },
      source: malformed,
      receipt: "b".repeat(64),
      assertCurrent() {},
      commit: os.commit,
      async retire() {
        throw new Error("malformed source must stay available");
      },
    }),
  ).rejects.toThrow("Shopping could not be saved securely");
  expect(os.writes).toHaveLength(0);
});

test("the matching owner can finish if the Pilot file was retired just before interruption", async () => {
  const os = fixture();
  const source = updateSnapshot();
  const owner = {
    accountId: source.accountId,
    accountInstance: source.accountInstance,
  };
  const receipt = "b".repeat(64);
  let pilotPresent = true;
  const recovery = { owner, receipt, assertCurrent() {}, commit: os.commit };
  await expect(
    openNativeShoppingStorage(os.bridge, {
      ...recovery,
      source,
      async retire() {
        pilotPresent = false;
        throw new Error("interrupted after protected Pilot retirement");
      },
    }),
  ).rejects.toThrow();
  expect(pilotPresent).toBeFalse();
  expect((await os.bridge.readShopping()).value).toBeNull();
  setShoppingStorage(
    await openNativeShoppingStorage(os.bridge, {
      ...recovery,
      source: null,
      retire: os.finish,
    }),
  );
  expect(loadShoppingCache(profile.id, packet().base.week)?.queue).toHaveLength(
    1,
  );
  expect(os.writes).toHaveLength(1);
});

test("a rollback sync after irreversible retirement cannot re-import the Pilot snapshot", async () => {
  const os = fixture();
  let pilot: NativeShoppingSnapshot | null = updateSnapshot();
  const owner = {
    accountId: pilot.accountId,
    accountInstance: pilot.accountInstance,
  };
  const recover = {
    owner,
    source: pilot,
    receipt: "b".repeat(64),
    assertCurrent() {},
    commit: os.commit,
    async retire() {
      // The native store durably hides the Pilot file before exposing pending edits.
      pilot = null;
      await os.finish();
    },
  };
  setShoppingStorage(await openNativeShoppingStorage(os.bridge, recover));
  expect(pilot).toBeNull();
  const compatibleFallback = await openNativeShoppingStorage(os.bridge);
  setShoppingStorage(compatibleFallback);
  const synced = packet();
  saveShoppingCache(profile.id, synced.base.week, { ...synced, queue: [] });
  await flushShoppingCache();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  expect(loadShoppingCache(profile.id, synced.base.week)?.queue).toEqual([]);
});

test("a changed public vault during pilot recovery cannot be overwritten or retire the source", async () => {
  const os = fixture();
  const source = updateSnapshot();
  const changed = packet();
  changed.base.revision = 42;
  const newer = updateSnapshot(profile.accountInstance!, changed);
  let retired = false;
  await expect(
    openNativeShoppingStorage(os.bridge, {
      owner: {
        accountId: source.accountId,
        accountInstance: source.accountInstance,
      },
      source,
      receipt: "b".repeat(64),
      assertCurrent() {},
      async commit(input) {
        await os.bridge.writeShopping({
          generation: input.generation,
          value: newer,
        });
        return os.commit(input);
      },
      async retire() {
        retired = true;
      },
    }),
  ).rejects.toThrow();
  expect(os.stored()).toEqual(newer);
  expect(os.writes).toHaveLength(1);
  expect(retired).toBeFalse();
});

test("withdrawal after protected commit leaves the Pilot vault available for the next eligible login", async () => {
  const os = fixture();
  const source = updateSnapshot();
  let active = true;
  let retired = false;
  const recovery = {
    owner: {
      accountId: source.accountId,
      accountInstance: source.accountInstance,
    },
    source,
    receipt: "b".repeat(64),
    assertCurrent() {
      if (!active) throw new Error("synthetic policy withdrawal");
    },
    async commit(input: Parameters<typeof os.commit>[0]) {
      const committed = await os.commit(input);
      active = false;
      return committed;
    },
    async retire() {
      retired = true;
      await os.finish();
    },
  };
  await expect(
    openNativeShoppingStorage(os.bridge, recovery),
  ).rejects.toThrow();
  expect(retired).toBeFalse();
  expect(os.writes).toHaveLength(1);
  active = true;
  await openNativeShoppingStorage(os.bridge, { ...recovery, source: null });
  expect(retired).toBeTrue();
  expect(os.writes).toHaveLength(1);
});

test("the committed update fences a writer that opened the public vault before the transfer", async () => {
  const os = fixture();
  const stale = await openNativeShoppingStorage(os.bridge);
  const source = updateSnapshot();
  const receipt = "b".repeat(64);
  await openNativeShoppingStorage(os.bridge, {
    owner: {
      accountId: source.accountId,
      accountInstance: source.accountInstance,
    },
    source,
    receipt,
    assertCurrent() {},
    commit: os.commit,
    retire: os.finish,
  });
  stale.setItem(
    "mychef.shopping.owner",
    JSON.stringify({ profile, week: packet().base.week }),
  );
  await expect(stale.flush()).rejects.toThrow();
  expect(JSON.parse(os.stored()!.payload).pilotRecovery).toBeUndefined();
  expect(os.writes).toHaveLength(1);
});

test("native ordinary shopping and exact pending edits survive relaunch across cached weeks", async () => {
  const os = fixture();
  const first = await openNativeShoppingStorage(os.bridge);
  setShoppingStorage(first);
  rememberShoppingOwner(profile, "2026-11-09");
  saveShoppingCache(profile.id, "2026-11-09", packet());
  saveShoppingCache(profile.id, "2026-11-16", packet("2026-11-16"));
  await flushShoppingCache();
  expect(os.stored()?.accountId).toBe(profile.id);
  expect(os.stored()?.accountInstance).toBe(profile.accountInstance!);
  const relaunched = await openNativeShoppingStorage(os.bridge);
  setShoppingStorage(relaunched);
  expect(pendingShoppingWeeks(profile.id)).toEqual([
    "2026-11-09",
    "2026-11-16",
  ]);
  expect(loadShoppingCache(profile.id, "2026-11-09")?.queue[0].key).toBe(
    "same-offline-operation",
  );
  const changes = loadShoppingCache(profile.id, "2026-11-09")!;
  changes.queue.push({ ...changes.queue[0], key: "second-offline-operation" });
  saveShoppingCache(profile.id, "2026-11-09", changes);
  await flushShoppingCache();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  expect(loadShoppingCache(profile.id, "2026-11-09")?.queue).toHaveLength(2);
});

test("imported shopping never enters the native snapshot and sign-out erases ordinary content", async () => {
  const os = fixture();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  rememberShoppingOwner(profile, "2026-11-09");
  saveShoppingCache(profile.id, "2026-11-09", packet());
  await flushShoppingCache();
  saveShoppingCache(profile.id, "2026-11-09", packet("2026-11-09", true));
  await flushShoppingCache();
  expect(JSON.stringify(os.writes)).not.toContain("PRIVATE_IMPORT_CANARY");
  expect(loadShoppingCache(profile.id, "2026-11-09")?.base.privateImports).toBe(
    true,
  );
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  expect(loadShoppingCache(profile.id, "2026-11-09")).toBeNull();
  saveShoppingCache(profile.id, "2026-11-16", packet("2026-11-16"));
  await flushShoppingCache();
  localShoppingSignOut(true);
  await flushShoppingCache();
  expect(os.stored()).toBeNull();
  expect(loadShoppingCache(profile.id, "2026-11-16")).toBeNull();
});

test("storage failure keeps edits in memory, reports failure and retries without web fallback", async () => {
  const os = fixture();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  rememberShoppingOwner(profile, "2026-11-09");
  os.fail(true);
  saveShoppingCache(profile.id, "2026-11-09", packet());
  await expect(flushShoppingCache()).rejects.toThrow(
    "Shopping could not be saved securely on this device.",
  );
  expect(loadShoppingCache(profile.id, "2026-11-09")?.queue).toHaveLength(1);
  os.fail(false);
  await flushShoppingCache();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  expect(loadShoppingCache(profile.id, "2026-11-09")?.queue).toHaveLength(1);
});

test("a snapshot with a substituted account incarnation is rejected", async () => {
  const os = fixture();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  rememberShoppingOwner(profile, "2026-11-09");
  saveShoppingCache(profile.id, "2026-11-09", packet());
  await flushShoppingCache();
  const saved = os.stored()!;
  os.bridge.readShopping = async () => ({
    value: { ...saved, accountInstance: "b".repeat(32) },
    generation: crypto.randomUUID(),
  });
  await expect(openNativeShoppingStorage(os.bridge)).rejects.toThrow();
});

test("a late write from the old account incarnation cannot change the replacement cache", async () => {
  const os = fixture();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  rememberShoppingOwner(profile, "2026-11-09");
  const replacement = { ...profile, accountInstance: "b".repeat(32) };
  expect(() => rememberShoppingOwner(replacement, "2026-11-09")).toThrow();
  localShoppingSignOut();
  await flushShoppingCache();
  // A new incarnation can start after erasure, but old callers remain fenced.
  const { explicitShoppingSignIn } = await import("./shopping-cache");
  explicitShoppingSignIn();
  rememberShoppingOwner(replacement, "2026-11-09");
  saveShoppingCache(
    profile.id,
    "2026-11-09",
    packet(),
    profile.accountInstance,
  );
  await flushShoppingCache();
  expect(loadShoppingCache(profile.id, "2026-11-09")).toBeNull();
  expect(os.stored()?.accountInstance).toBe(replacement.accountInstance);
});

test("erasure fences an outstanding native write before the replacement account persists", async () => {
  const os = fixture();
  const storage = await openNativeShoppingStorage(os.bridge);
  setShoppingStorage(storage);
  let started!: () => void, release!: () => void;
  const ready = new Promise<void>((resolve) => {
    started = resolve;
  });
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  const original = os.bridge.writeShopping;
  let first = true;
  os.bridge.writeShopping = async (value) => {
    if (first) {
      first = false;
      started();
      await gate;
    }
    await original(value);
  };
  rememberShoppingOwner(profile, "2026-11-09");
  saveShoppingCache(profile.id, "2026-11-09", packet());
  const oldWrite = flushShoppingCache().catch(() => undefined);
  await ready;
  await storage.erase();
  const replacement = { ...profile, id: "2", accountInstance: "c".repeat(32) };
  rememberShoppingOwner(replacement, "2026-11-16");
  release();
  await oldWrite;
  await flushShoppingCache();
  expect(os.stored()?.accountId).toBe("2");
  expect(os.stored()?.payload).not.toContain("Carrots");
});

test("the real native factory erases the prior account before storing replacement credentials", async () => {
  const os = fixture();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  rememberShoppingOwner(profile, "2026-11-09");
  saveShoppingCache(profile.id, "2026-11-09", packet());
  await flushShoppingCache();
  const replacement = { ...profile, id: "2", accountInstance: "b".repeat(32) };
  let refresh: string | null = "e".repeat(64),
    checked = false;
  const native: NativeBridge = {
    async configuration() {
      return { platform: "ios", apiOrigin: "https://localhost:8977" };
    },
    async readRefresh() {
      return { value: refresh };
    },
    async writeRefresh({ value }) {
      if (value === "d".repeat(64)) {
        expect(os.stored()).toBeNull();
        expect(loadShoppingCache(profile.id, "2026-11-09")).toBeNull();
        checked = true;
      }
      refresh = value;
    },
    async cancelRequest() {},
    async request({ path }) {
      const login = path.endsWith("/login");
      return {
        status: 200,
        headers: { "Content-Type": "application/json" },
        body: btoa(
          JSON.stringify({
            user: login ? replacement : profile,
            csrfToken: "",
            native: {
              accessToken: (login ? "c" : "a").repeat(64),
              refreshToken: (login ? "d" : "e").repeat(64),
              accessExpiresUnix: Math.floor(Date.now() / 1000) + 300,
              sessionExpiresUnix: Math.floor(Date.now() / 1000) + 3600,
            },
          }),
        ),
      };
    },
  };
  const transport = await createNativeTransport(native, "ios");
  await transport.request("/api/v1/login", { method: "POST", body: "{}" });
  expect(checked).toBe(true);
});

test("a delayed background reader cannot remember the old account after erasure", async () => {
  const os = fixture();
  setShoppingStorage(await openNativeShoppingStorage(os.bridge));
  rememberShoppingOwner(profile, "2026-11-09");
  await flushShoppingCache();
  const started = shoppingCacheEpoch();
  await forgetShoppingDevice();
  rememberShoppingOwner(profile, "2026-11-09", started);
  saveShoppingCache(
    profile.id,
    "2026-11-09",
    packet(),
    profile.accountInstance,
    started,
  );
  await flushShoppingCache();
  expect(os.stored()).toBeNull();
});

test("each installation retains only its own pending edits for the same account", async () => {
  const preview = fixture();
  const candidate = fixture();
  const week = "2026-11-09";
  async function open(os: ReturnType<typeof fixture>) {
    setShoppingStorage(await openNativeShoppingStorage(os.bridge));
    rememberShoppingOwner(profile, week);
  }
  async function save(key: string) {
    const changes = packet(week);
    changes.queue[0].key = key;
    saveShoppingCache(profile.id, week, changes);
    await flushShoppingCache();
  }

  await open(preview);
  await save("preview-pending-edit");
  await open(candidate);
  expect(loadShoppingCache(profile.id, week)).toBeNull();
  await save("candidate-pending-edit");
  await open(preview);
  expect(
    loadShoppingCache(profile.id, week)?.queue.map(({ key }) => key),
  ).toEqual(["preview-pending-edit"]);
  await open(candidate);
  expect(
    loadShoppingCache(profile.id, week)?.queue.map(({ key }) => key),
  ).toEqual(["candidate-pending-edit"]);
});
