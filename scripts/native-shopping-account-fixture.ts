import { strict as assert } from "node:assert";
import type { NativeShoppingSnapshot } from "../web/src/native-shopping";

const week = "2026-11-09";
const original = { id: "1", accountInstance: "a".repeat(32) };
const recreated = { id: "1", accountInstance: "b".repeat(32) };
const receipt = "c".repeat(64);
const queue = ["old-carrots", "old-rice"];
function list(keys: string[]) {
  return {
    base: { week, revision: 1, sourceVersion: "fixture", items: [], meals: [] },
    queue: keys.map((key) => ({
      key,
      edit: { kind: "state" as const, id: key, state: "basket" as const },
    })),
  };
}
const originalSnapshot: NativeShoppingSnapshot = {
  version: 1,
  accountId: original.id,
  accountInstance: original.accountInstance,
  payload: JSON.stringify({
    version: 1,
    entries: {
      "mychef.shopping.owner": JSON.stringify({ profile: original, week }),
      [`mychef.shopping.list.${original.id}.${week}`]: JSON.stringify(
        list(queue),
      ),
    },
  }),
};

let active: NativeShoppingSnapshot | null = originalSnapshot;
let activePending = true;
let held: NativeShoppingSnapshot | null = null;
let generation: string = crypto.randomUUID();
let refresh: string | null = null;
let requested = recreated;
let ordinaryReadResets = 0;
let publicMode: "open" | "reviewer" | "closed" = "open";
let prompts = 0;
let registrationStops = 0;
let holdPolicy = false;
let dropPolicy = false;
const policyReads: (() => void)[] = [];
const originalAccess = "0".repeat(64);
const recreatedAccess = "1".repeat(64);
const methods = [
  "configuration",
  "request",
  "cancelRequest",
  "readRuntime",
  "readPublicRefresh",
  "writePublicRefresh",
  "readPublicShopping",
  "writePublicShopping",
  "clearPublicShopping",
  "pilotShoppingUpdate",
  "reminderPermission",
  "reminderRegistration",
  "stopReminderRegistration",
];
const signedBytes = (input: unknown) => ({
  status: 200,
  headers: { "content-type": "application/json" },
  body: btoa(JSON.stringify(input)),
});
const forgetOrdinaryStorage = () => {
  assert(!activePending);
  active = null;
  generation = crypto.randomUUID();
};
const browser = new EventTarget();
Object.defineProperties(globalThis, {
  window: { value: browser },
  document: { value: new EventTarget() },
  CapacitorCustomPlatform: { value: { name: "android" } },
  Capacitor: {
    writable: true,
    value: {
      PluginHeaders: [
        {
          name: "MyChefNative",
          methods: methods
            .map((name) => ({ name, rtype: "promise" }))
            .concat([
              { name: "addListener", rtype: "callback" },
              { name: "removeListener", rtype: "callback" },
            ]),
        },
      ],
      nativeCallback: async () => "fixture-listener",
      async nativePromise(
        _plugin: string,
        method: string,
        input: Record<string, unknown>,
      ) {
        const reply = (value: Record<string, unknown> = {}) => ({
          ...value,
          _callNonce: input._callNonce,
        });
        switch (method) {
          case "configuration":
            return reply({
              platform: "android",
              apiOrigin: "https://mychef.dev",
              identityLane: "public-app",
            });
          case "readRuntime":
            return reply({ online: true, active: false, back: false });
          case "reminderPermission":
            prompts++;
            return reply({ allowed: true });
          case "reminderRegistration":
            return reply({ allowed: true, token: null });
          case "stopReminderRegistration":
            registrationStops++;
            return reply();
          case "request": {
            if (input.path === "/api/native/v1/identity-status") {
              if (dropPolicy) throw new Error("Synthetic interrupted policy check");
              if (holdPolicy) await new Promise<void>((resolve) => policyReads.push(resolve));
              return reply(
                signedBytes({ mode: publicMode, active: publicMode === "open", revision: 3 }),
              );
            }
            if (String(input.path).endsWith("/logout"))
              return reply({ status: 204, headers: {}, body: "" });
            const login = String(input.path).endsWith("/login");
            if (!login)
              assert(
                String(input.path).endsWith("/session"),
                "Unexpected fixture server request",
              );
            const now = Math.floor(Date.now() / 1000);
            const accessToken = !login
              ? "2".repeat(64)
              : requested === original
                ? originalAccess
                : recreatedAccess;
            return reply(
              signedBytes({
                user: login ? requested : null,
                native: {
                  accessToken,
                  refreshToken: !login
                    ? "3".repeat(64)
                    : requested === original
                      ? "4".repeat(64)
                      : "5".repeat(64),
                  accessExpiresUnix: now + 60,
                  sessionExpiresUnix: now + 1800,
                },
              }),
            );
          }
          case "pilotShoppingUpdate":
            if (
              input.accessToken === recreatedAccess &&
              input.step === "inspect"
            ) {
              assert(activePending && active === originalSnapshot);
              held = active;
              active = null;
              activePending = false;
              generation = crypto.randomUUID();
              return reply({ value: null, storageChanged: true });
            }
            assert.equal(input.accessToken, originalAccess);
            if (input.step === "inspect") {
              assert.equal(active, null);
              active = held;
              held = null;
              activePending = true;
              generation = crypto.randomUUID();
              return reply({ committedReceipt: receipt, storageChanged: true });
            }
            assert.equal(input.step, "retire");
            assert(
              activePending && active === originalSnapshot && held === null,
            );
            assert.equal(input.receipt, receipt);
            activePending = false;
            generation = crypto.randomUUID();
            return reply({ generation });
          case "readPublicRefresh":
            return reply({ value: refresh });
          case "writePublicRefresh":
            if (!input.expected || input.expected === refresh)
              refresh = input.value as string | null;
            return reply();
          case "readPublicShopping":
            if (held) ordinaryReadResets++;
            return reply({ generation, value: activePending ? null : active });
          case "writePublicShopping":
            assert.equal(
              input.generation,
              generation,
              "WebView used the stale pre-transfer generation",
            );
            assert(!activePending);
            active = input.value as NativeShoppingSnapshot | null;
            return reply();
          case "clearPublicShopping":
            forgetOrdinaryStorage();
            return reply({ generation });
          case "cancelRequest":
            return reply();
          default:
            throw new Error(`Unexpected fixture bridge call: ${method}`);
        }
      },
    },
  },
});

try {
  const { initializeNativePlatform } =
    await import("../web/src/native-platform");
  const { platformRequest } = await import("../web/src/platform");
  const {
    rememberShoppingOwner,
    saveShoppingCache,
    loadShoppingCache,
    flushShoppingCache,
    forgetShoppingDevice,
  } = await import("../web/src/shopping-cache");
  assert(await initializeNativePlatform());
  const login = () =>
    platformRequest("/api/v1/login", { method: "POST", body: "{}" });
  assert.equal((await login()).status, 200);
  assert(held === originalSnapshot && active === null);
  assert(
    ordinaryReadResets > 0,
    "WebView did not reopen storage after detaching the original queue",
  );
  assert.equal(loadShoppingCache(recreated.id, week), null);
  rememberShoppingOwner(
    recreated as Parameters<typeof rememberShoppingOwner>[0],
    week,
  );
  saveShoppingCache(
    recreated.id,
    week,
    list(["recreated-apples"]),
    recreated.accountInstance,
  );
  await flushShoppingCache();
  assert(
    active &&
      (active as NativeShoppingSnapshot).accountInstance ===
        recreated.accountInstance,
  );
  assert.equal(
    loadShoppingCache(recreated.id, week)?.queue[0]?.key,
    "recreated-apples",
  );
  assert.equal(held, originalSnapshot);

  await forgetShoppingDevice();
  await platformRequest("/api/v1/logout", { method: "POST" });
  assert.equal(active, null);
  assert.equal(held, originalSnapshot);
  requested = original;
  assert.equal((await login()).status, 200);
  assert.deepEqual(
    loadShoppingCache(original.id, week)?.queue.map(({ key }) => key),
    queue,
  );
  assert.equal(held, null);
  const { enableReminderDevice, hasReminderBridge, reminderDeviceActive } =
    await import("../web/src/reminder-device");
  const { refreshNativeIdentity } = await import("../web/src/native-app-identity");
  assert(hasReminderBridge(), "ordinary native mode omitted the reminder bridge");
  assert.equal(prompts, 0, "native startup prompted for notification permission");
  assert(await enableReminderDevice(true));
  assert.equal(prompts, 1);
  assert(reminderDeviceActive());
  const beforeReconnect = registrationStops;
  browser.dispatchEvent(new Event("online"));
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert(hasReminderBridge() && reminderDeviceActive(), "same-revision reconnect dropped opted-in reminders");
  assert.equal(registrationStops, beforeReconnect);
  assert.equal(prompts, 1);
  const beforeWithdrawal = registrationStops;
  publicMode = "closed";
  await refreshNativeIdentity();
  assert(!hasReminderBridge() && !reminderDeviceActive());
  assert.equal(registrationStops, beforeWithdrawal + 1);
  publicMode = "reviewer";
  await refreshNativeIdentity();
  assert(!hasReminderBridge() && !(await enableReminderDevice(true)));
  assert.equal(prompts, 1);
  publicMode = "open";
  await refreshNativeIdentity();
  assert(hasReminderBridge() && !reminderDeviceActive());
  assert.equal(prompts, 1, "reopening the public lane silently re-enabled reminders");

  const { setPlatformTransport } = await import("../web/src/platform");
  const { captureReminderOpen, listenForReminderOpen, peekReminderOpen } =
    await import("../web/src/reminder-device");
  const { suspendNativeIdentity } = await import("../web/src/native-app-identity");
  const reference = "d".repeat(32);
  let delivered = 0;
  let visits = 0;
  let failTap = false;
  setPlatformTransport({
    native: true,
    forget: async () => {},
    async request(path, options) {
      assert.equal(path, "/api/v1/planning-reminders/open");
      assert.deepEqual(JSON.parse(String(options?.body)), { reference });
      delivered++;
      if (failTap) return new Response(null, { status: 503 });
      return Response.json({ week });
    },
  });
  const unlisten = listenForReminderOpen((target) => {
    assert.equal(target, week);
    visits++;
  }, () => assert.fail("transient policy verification discarded a valid tap"));
  holdPolicy = true;
  suspendNativeIdentity();
  captureReminderOpen(reference);
  const latest = refreshNativeIdentity();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(policyReads.length, 2);
  policyReads.shift()?.();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(peekReminderOpen(), reference, "superseded verification discarded the tap");
  assert.equal(delivered, 0);
  policyReads.shift()?.();
  await latest;
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(delivered, 1);
  assert.equal(visits, 1);
  assert.equal(peekReminderOpen(), null);
  holdPolicy = false;
  dropPolicy = true;
  captureReminderOpen(reference);
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(peekReminderOpen(), reference, "temporary network failure discarded the tap");
  assert.equal(delivered, 1);
  dropPolicy = false;
  await refreshNativeIdentity();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(delivered, 2);
  assert.equal(visits, 2);
  assert.equal(peekReminderOpen(), null);
  failTap = true;
  captureReminderOpen(reference);
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(peekReminderOpen(), reference, "temporary reminder route failure discarded the tap");
  assert.equal(delivered, 3, "temporary route failure retried without another policy check");
  failTap = false;
  await refreshNativeIdentity();
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(delivered, 4);
  assert.equal(visits, 3);
  assert.equal(peekReminderOpen(), null);
  publicMode = "closed";
  captureReminderOpen(reference);
  await new Promise((resolve) => setTimeout(resolve, 0));
  assert.equal(peekReminderOpen(), null);
  assert.equal(delivered, 4, "confirmed pause allowed another tap request");
  unlisten();
  console.log(
    "The real WebView bootstrap reopened the protected vault after an account switch and recovered the original queue.",
  );
} finally {
  browser.dispatchEvent(new Event("pagehide"));
}
