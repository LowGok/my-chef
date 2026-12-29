import { expect, spyOn, test } from "bun:test";
import { resolve } from "node:path";
import { installNativeIdentity, publicNativeAdmission, type PublicNativeAdmission } from "./native-app-identity";
import { setShoppingStorage } from "./shopping-cache";
import {
  createNativeTransport,
  runNativeStartupStep,
  NativeStartupError,
  type NativeBridge,
} from "./native-platform";

test("native startup failures carry a stable reference without bridge error data", async () => {
  const details = "synthetic private native diagnostic";
  const error = await runNativeStartupStep("storage", () => {
    throw new Error(details);
  }).catch((failure: unknown) => failure);
  expect(error).toBeInstanceOf(NativeStartupError);
  expect((error as NativeStartupError).reference).toBe("MYC-02");
  expect(String(error)).not.toContain(details);
  expect((error as Error).cause).toBeUndefined();
  await expect(runNativeStartupStep("device", async () => true)).resolves.toBe(
    true,
  );
});

test("the public WebView writes a recreated account's own queue and restores the original on return", () => {
  const fixture = resolve(import.meta.dir, "../../scripts/native-shopping-account-fixture.ts");
  const result = Bun.spawnSync([process.execPath, fixture]);
  expect(result.exitCode, result.stderr.toString()).toBe(0);
  expect(result.stdout.toString()).toContain("recovered the original queue");
});

function bridge() {
  let refresh: string | null = null;
  const calls: Parameters<NativeBridge["request"]>[0][] = [];
  const native: NativeBridge = {
    async configuration() {
      return {
        platform: "ios",
        apiOrigin: "https://fixture-node.tailtest.ts.net:8977",
      };
    },
    async readRefresh() {
      return { value: refresh };
    },
    async writeRefresh({ value }) {
      refresh = value;
    },
    async cancelRequest() {},
    async request(value) {
      calls.push(value);
      const json =
        value.path.endsWith("/session") && value.method === "POST"
          ? {
              native: {
                accessToken: "a".repeat(64),
                refreshToken: "b".repeat(64),
                accessExpiresUnix: Math.floor(Date.now() / 1000) + 300,
                sessionExpiresUnix: Math.floor(Date.now() / 1000) + 3600,
              },
            }
          : { ok: true };
      return {
        status: 200,
        headers: { "Content-Type": "application/json" },
        body: btoa(JSON.stringify(json)),
      };
    },
  };
  return { native, calls, stored: () => refresh };
}

test("the public configuration starts closed without using private session storage", async () => {
  const { native, calls } = bridge();
  native.configuration = async () => ({
    platform: "ios",
    apiOrigin: "https://mychef.dev",
    identityLane: "public-app",
  });
  let storageCalls = 0;
  native.readRefresh = async () => { storageCalls++; return { value: "a".repeat(64) }; };
  native.writeRefresh = async () => { storageCalls++; };
  const transport = await createNativeTransport(native, "ios");
  expect(transport.native).toBe(true);
  expect((await transport.request("/api/v1/billing/checkout", { method: "POST" })).status).toBe(404);
  expect(storageCalls).toBe(0);
  expect(calls).toHaveLength(0);
});

test("ordinary Shopping update gets only the new login bearer after the current policy is checked", async () => {
  const { native } = bridge();
  native.configuration = async () => ({
    platform: "ios",
    apiOrigin: "https://mychef.dev",
    identityLane: "public-app",
  });
  native.readRefresh = async () => { throw new Error("prior credential used"); };
  native.readPublicRefresh = async () => ({ value: null });
  const refreshWrites: string[] = [];
  native.writePublicRefresh = async (input) => { if (input.value) refreshWrites.push(input.value); };
  const owner = { id: "41", accountInstance: "f".repeat(32) };
  native.request = async (input) => {
    const login = input.path.endsWith("/login");
    const now = Math.floor(Date.now() / 1000);
    return {
      status: 200,
      headers: { "content-type": "application/json" },
      body: btoa(JSON.stringify({
        user: login ? owner : null,
        native: { accessToken: (login ? "c" : "a").repeat(64), refreshToken: (login ? "d" : "b").repeat(64),
          accessExpiresUnix: now + 60, sessionExpiresUnix: now + 1800 },
      })),
    };
  };
  let admission: PublicNativeAdmission = { mode: "open", revision: 1 };
  const transfers: Array<{ owner: unknown; token: string }> = [];
  const transport = await createNativeTransport(native, "ios", () => admission, async (current, update) => {
    expect(current).toBe(admission);
    if (!update) return;
    update.assertCurrent();
    transfers.push({ owner: update.owner, token: update.accessToken });
    expect(refreshWrites).toEqual(["b".repeat(64)]);
  });
  await transport.request("/api/v1/session");
  expect(transfers).toEqual([]);
  const signedIn = await transport.request("/api/v1/login", { method: "POST", body: "{}" });
  expect(await signedIn.json()).toEqual({ user: owner });
  expect(transfers).toEqual([{ owner: { accountId: owner.id, accountInstance: owner.accountInstance }, token: "c".repeat(64) }]);
  expect(refreshWrites).toEqual(["b".repeat(64), "d".repeat(64)]);
  admission = { mode: "closed" };
  expect((await transport.request("/api/v1/login", { method: "POST", body: "{}" })).status).toBe(503);
  expect(transfers).toHaveLength(1);
});

test("public logout cancels an admitted Shopping recovery before native storage completes", async () => {
  const { native } = bridge();
  native.configuration = async () => ({ platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  native.readPublicRefresh = async () => ({ value: null });
  const installed: Array<string | null> = [];
  native.writePublicRefresh = async ({ value }) => { installed.push(value); };
  native.request = async ({ path }) => {
    const headers: Record<string, string> = { "content-type": "application/json" };
    if (path.endsWith("/logout")) return { status: 204, headers, body: "" };
    const login = path.endsWith("/login");
    const now = Math.floor(Date.now() / 1000);
    return {
      status: 200, headers,
      body: btoa(JSON.stringify({
        user: { id: "41", accountInstance: "a".repeat(32) },
        native: { accessToken: (login ? "c" : "a").repeat(64), refreshToken: (login ? "d" : "b").repeat(64), accessExpiresUnix: now + 60,
          sessionExpiresUnix: now + 1800 },
      })),
    };
  };
  const admission: PublicNativeAdmission = { mode: "open", revision: 1 };
  let admit!: () => void;
  const atStorage = new Promise<void>((ready) => { admit = ready; });
  let cancelled = false;
  const transport = await createNativeTransport(native, "ios", () => admission, async (_current, update) => {
    if (!update) return;
    await new Promise<void>((done) => {
      update.signal.addEventListener("abort", () => { cancelled = true; done(); }, { once: true });
      admit();
    });
    update.assertCurrent();
  });
  const attempt = transport.request("/api/v1/login", { method: "POST", body: "{}" }).catch((error: unknown) => error);
  await atStorage;
  await transport.forget();
  expect(cancelled).toBeTrue();
  expect((await attempt as Error).name).toBe("AbortError");
  expect(installed).not.toContain("d".repeat(64));
});

test.each([401, 200])("supersession during a durable login write preserves only the latest session (%i)", async (replacementStatus) => {
  const { native } = bridge();
  native.configuration = async () => ({ platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  const oldRefresh = "d".repeat(64), newRefresh = "f".repeat(64);
  let stored: string | null = null;
  let enterWrite!: () => void, releaseWrite!: () => void, enterReplacement!: () => void;
  const inWrite = new Promise<void>((ready) => { enterWrite = ready; });
  const heldWrite = new Promise<void>((ready) => { releaseWrite = ready; });
  const replacementSent = new Promise<void>((ready) => { enterReplacement = ready; });
  const conditionalErasures: string[] = [];
  native.readPublicRefresh = async () => ({ value: stored });
  native.writePublicRefresh = async ({ value, expected }) => {
    if (value === oldRefresh) {
      enterWrite();
      await heldWrite;
    }
    if (expected !== undefined) {
      conditionalErasures.push(expected);
      if (expected !== stored) return;
    }
    stored = value;
  };
  let logins = 0;
  native.request = async ({ path }) => {
    const headers: Record<string, string> = { "content-type": "application/json" };
    if (path.endsWith("/logout")) return { status: 204, headers, body: "" };
    const login = path.endsWith("/login") ? ++logins : 0;
    if (login === 2) {
      enterReplacement();
      if (replacementStatus === 401) return { status: 401, headers, body: btoa("{}") };
    }
    const now = Math.floor(Date.now() / 1000);
    return {
      status: 200, headers, body: btoa(JSON.stringify({
        user: { id: "41", accountInstance: "a".repeat(32) },
        native: { accessToken: (login === 2 ? "e" : login ? "c" : "a").repeat(64),
          refreshToken: login === 2 ? newRefresh : login ? oldRefresh : "b".repeat(64),
          accessExpiresUnix: now + 60, sessionExpiresUnix: now + 1800 },
      })),
    };
  };
  const admission: PublicNativeAdmission = { mode: "open", revision: 1 };
  const transport = await createNativeTransport(native, "ios", () => admission);
  const signIn = () => transport.request("/api/v1/login", { method: "POST", body: "{}" });
  const interrupted = signIn().catch((error: unknown) => error);
  await inWrite;
  const replacement = signIn();
  await replacementSent;
  releaseWrite();
  expect((await interrupted as Error).name).toBe("AbortError");
  expect((await replacement).status).toBe(replacementStatus);
  expect(conditionalErasures).toEqual([oldRefresh]);
  expect<string | null>(stored).toBe(replacementStatus === 200 ? newRefresh : null);
});

test("the public reviewer session works without the newer static Response.json API", async () => {
  const { native } = bridge();
  native.configuration = async () => ({ platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  native.request = async () => ({ status: 401, headers: {}, body: "" });
  const transport = await createNativeTransport(native, "ios");
  const unsupported = spyOn(Response, "json").mockImplementation(() => { throw new Error("Unavailable on iOS 15"); });
  try {
    expect(await (await transport.request("/api/v1/session")).json()).toEqual({ user: null, csrfToken: "" });
  } finally {
    unsupported.mockRestore();
  }
});

test.each(["ios", "android"] as const)("%s reviewer sign-in uses the native-owned exchange and only scoped core routes", async (platform) => {
  const { native, calls } = bridge();
  native.configuration = async () => ({ platform, apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  native.readRefresh = async () => { throw new Error("must not read the Pilot refresh token"); };
  let signedIn = false;
  native.request = async (value) => {
    calls.push(value);
    if (value.path.endsWith("/reviewer/login")) signedIn = true;
    if (value.path.endsWith("/reviewer/logout")) signedIn = false;
    const profile = value.path.endsWith("/reviewer/profile");
    return { status: profile && !signedIn ? 401 : value.path.endsWith("/reviewer/logout") ? 204 : 200,
      headers: { "content-type": "application/json" },
      body: btoa(JSON.stringify(profile && signedIn ? { id: "41", accountInstance: "a".repeat(32) } : {})) };
  };
  const transport = await createNativeTransport(native, platform);
  expect(await (await transport.request("/api/v1/session")).json()).toEqual({ user: null, csrfToken: "" });
  const login = await transport.request("/api/v1/login", {
    method: "POST", body: '{"email":"reviewer@example.test","password":"fixture only"}',
    headers: { Authorization: `Bearer ${"b".repeat(64)}`, "X-MyChef-Reviewer-Proof": "old", Cookie: "private=session" },
  });
  expect(await login.json()).toMatchObject({ csrfToken: "", user: { id: "41", accountInstance: "a".repeat(32) } });
  expect(calls.map(x => x.path)).toEqual([
    "/api/native/v1/reviewer/profile", "/api/native/v1/reviewer/login", "/api/native/v1/reviewer/profile",
  ]);
  expect(calls[1].headers).toEqual({ accept: "application/json", "content-type": "application/json" });
  expect((await transport.request("/api/v1/menus?from=2026-12-07&to=2026-12-14")).status).toBe(200);
  expect((await transport.request("/api/v1/shopping/2026-12-07", { method: "PUT", body: "{}" })).status).toBe(200);
  expect((await transport.request("/api/v1/menus?userId=5")).status).toBe(404);
  expect((await transport.request("/api/v1/menus", { method: "POST" })).status).toBe(404);
  await transport.forget();
  expect(calls.at(-1)).toMatchObject({ method: "POST", path: "/api/native/v1/reviewer/logout" });
  expect(await (await transport.request("/api/v1/session")).json()).toMatchObject({ user: null });
});

test.each(["ios", "android"] as const)("%s reviewer logout stays pending through ambiguity and completes only on confirmation", async (platform) => {
  const { native } = bridge();
  native.configuration = async () => ({ platform, apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  let attempts = 0;
  let nextStatus = 503;
  let resolve!: (value: { status: number; headers: Record<string, string>; body: string }) => void;
  native.request = async ({ path }) => {
    if (path === "/api/native/v1/reviewer/profile") return { status: 401, headers: {}, body: "" };
    expect(path).toBe("/api/native/v1/reviewer/logout");
    attempts++;
    if (attempts === 1) return new Promise((done) => { resolve = done; });
    return { status: nextStatus, headers: {}, body: "" };
  };
  const transport = await createNativeTransport(native, platform);
  await transport.forget();
  const first = transport.completeServerLogout!();
  expect(await (await transport.request("/api/v1/session")).json()).toMatchObject({ user: null });
  expect(attempts).toBe(1);
  resolve({ status: 503, headers: {}, body: "" });
  await expect(first).rejects.toThrow();
  nextStatus = 200;
  await expect(transport.completeServerLogout!()).rejects.toThrow();
  nextStatus = 204;
  await expect(transport.completeServerLogout!()).resolves.toBeUndefined();
  await expect(transport.completeServerLogout!()).resolves.toBeUndefined();
  expect(attempts).toBe(3);
});

test.each(["ios", "android"] as const)("%s production reviewer revocation requires confirmation without touching ordinary authority", async (platform) => {
  const { native } = bridge();
  native.configuration = async () => ({ platform, apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  let admission: PublicNativeAdmission = { mode: "reviewer", revision: 1 };
  const requests: string[] = [];
  const statuses = [503, 204];
  native.request = async ({ path }) => {
    requests.push(path);
    return { status: statuses.shift()!, headers: {}, body: "" };
  };
  const transport = await createNativeTransport(native, platform, () => admission);
  expect(typeof transport.completeServerLogout).toBe("function");
  await expect(transport.completeServerLogout!()).rejects.toThrow();
  await expect(transport.completeServerLogout!()).resolves.toBeUndefined();
  admission = { mode: "open", revision: 2 };
  expect(transport.completeServerLogout).toBeUndefined();
  expect(requests).toEqual(Array(2).fill("/api/native/v1/reviewer/logout"));
});

test.each(["ios", "android"] as const)("%s reviewer can retry after login succeeds but profile retrieval fails", async (platform) => {
  for (const failedProfile of ["503", "network", "malformed"] as const) {
    const { native } = bridge();
    native.configuration = async () => ({ platform, apiOrigin: "https://mychef.dev", identityLane: "public-app" });
    const trace: string[] = [];
    let bearer = false;
    let profileRead = 0;
    let logoutCount = 0;
    const reply = (status: number, body = "") => ({ status, headers: {}, body: btoa(body) });
    native.request = async ({ path }) => {
      const route = path.split("/").at(-1)!;
      trace.push(route);
      if (route === "login") {
        if (bearer) return reply(409);
        bearer = true;
        return reply(204);
      }
      if (route === "logout") {
        logoutCount++;
        if (failedProfile === "503" && logoutCount === 1) return reply(503);
        bearer = false;
        return reply(204);
      }
      expect(route).toBe("profile");
      if (!bearer) return reply(401);
      if (++profileRead === 1) {
        if (failedProfile === "network") throw new Error("fixture read unavailable");
        if (failedProfile === "503") return reply(503);
        return reply(200, '{"id":"41"}');
      }
      return reply(200, JSON.stringify({ id: "41", accountInstance: "a".repeat(32) }));
    };
    const transport = await createNativeTransport(native, platform);
    const login = () => transport.request("/api/v1/login", { method: "POST", body: '{"email":"reviewer@example.test","password":"fixture only"}' });
    if (failedProfile === "503") expect((await login()).status).toBe(503);
    else await expect(login()).rejects.toThrow();
    expect(trace.slice(0, 3)).toEqual(["login", "profile", "logout"]);
    expect(await (await login()).json()).toMatchObject({ user: { id: "41" } });
    expect(trace).toEqual(failedProfile === "503"
      ? ["login", "profile", "logout", "logout", "login", "profile"]
      : ["login", "profile", "logout", "login", "profile"]);
  }
});

test("reviewer sign-out supersedes an unfinished login profile without touching a later grant", async () => {
  const { native } = bridge();
  native.configuration = async () => ({ platform: "android", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  let logouts = 0;
  let loads = 0;
  let release!: () => void;
  let entered!: () => void;
  const waiting = new Promise<void>((ready) => { entered = ready; });
  const reply = (status: number, body = "") => ({ status, headers: {}, body: btoa(body) });
  native.request = async ({ path }) => {
    if (path.endsWith("/logout")) { logouts++; return reply(204); }
    if (path.endsWith("/login")) return reply(204);
    if (++loads === 1) await new Promise<void>((done) => { release = done; entered(); });
    return reply(200, JSON.stringify({ id: "41", accountInstance: "a".repeat(32) }));
  };
  const transport = await createNativeTransport(native, "android");
  const login = () => transport.request("/api/v1/login", { method: "POST", body: '{"email":"reviewer@example.test","password":"fixture only"}' });
  const obsolete = login();
  await waiting;
  await transport.completeServerLogout!();
  release();
  await expect(obsolete).rejects.toMatchObject({ name: "AbortError" });
  expect(await (await login()).json()).toMatchObject({ user: { id: "41" } });
  expect(logouts).toBe(1);
});

test("a public origin is accepted only with the exact production lane", async () => {
  for (const [identityLane, apiOrigin] of [
    ["app", "https://mychef.dev"],
    ["public-app", "https://fixture-node.tailtest.ts.net"],
    ["public-app", "https://mychef.dev:443"],
    ["public-app", "https://mychef.dev/app/"],
  ] as const) {
    const { native, calls } = bridge();
    native.configuration = async () => ({ platform: "ios", identityLane, apiOrigin });
    await expect(createNativeTransport(native, "ios")).rejects.toThrow();
    expect(calls).toHaveLength(0);
  }
});

test("native bootstrap uses only the protected bridge and marshals API bodies without cookies", async () => {
  const { native, calls, stored } = bridge();
  const transport = await createNativeTransport(native, "ios");
  const data = new FormData();
  data.set(
    "photo",
    new File(["synthetic photo"], "dish.jpg", { type: "image/jpeg" }),
  );
  await transport.request("/api/v1/personal-recipes/photo", {
    method: "POST",
    body: data,
    headers: {
      Cookie: "private",
      Origin: "foreign",
      "Idempotency-Key": "same-operation",
      "X-MyChef-Analytics-Revision": "7",
    },
  });
  expect(stored()).toBe("b".repeat(64));
  const last = calls.at(-1)!;
  expect(last.path).toBe("/api/native/v1/personal-recipes/photo");
  expect(last.headers.authorization).toBe("Bearer " + "a".repeat(64));
  expect(last.headers.cookie).toBeUndefined();
  expect(last.headers.origin).toBeUndefined();
  expect(last.headers["idempotency-key"]).toBe("same-operation");
  expect(last.headers["x-mychef-analytics-revision"]).toBe("7");
  expect(last.headers["content-type"]).toContain(
    "multipart/form-data; boundary=",
  );
  expect(atob(last.body!)).toContain("synthetic photo");
  expect(
    JSON.stringify(await (await transport.request("/api/v1/menu")).json()),
  ).toBe('{"ok":true}');
});

test("a native session read never invokes WebView body serialization", async () => {
  const { native, calls } = bridge();
  const transport = await createNativeTransport(native, "ios");
  const read = Request.prototype.arrayBuffer;
  Request.prototype.arrayBuffer = function () {
    if (this.method === "GET")
      return Promise.reject(
        new Error("This WebView cannot read an absent body"),
      );
    return read.call(this);
  };
  try {
    expect((await transport.request("/api/v1/session")).ok).toBe(true);
    expect(calls.at(-1)).toMatchObject({
      path: "/api/native/v1/session",
      method: "GET",
      headers: { authorization: "Bearer " + "a".repeat(64) },
    });
    expect(calls.at(-1)?.body).toBeUndefined();
  } finally {
    Request.prototype.arrayBuffer = read;
  }
});

test("native bootstrap blocks foreign configuration, unavailable secure storage and redirects", async () => {
  for (const configuration of [
    { platform: "android", apiOrigin: "https://localhost" },
    { platform: "ios", apiOrigin: "https://foreign.test" },
    { platform: "ios", apiOrigin: "http://localhost" },
  ]) {
    const { native, calls } = bridge();
    native.configuration = async () => configuration;
    await expect(createNativeTransport(native, "ios")).rejects.toThrow();
    expect(calls).toHaveLength(0);
  }
  const { native, calls } = bridge();
  native.readRefresh = async () => {
    throw new Error("private OS detail");
  };
  const transport = await createNativeTransport(native, "ios");
  await expect(transport.request("/api/v1/session")).rejects.toThrow(
    "Protected device storage is unavailable.",
  );
  expect(calls).toHaveLength(0);
  const second = bridge();
  second.native.request = async () => ({
    status: 302,
    headers: { location: "https://foreign.test" },
    body: "",
  });
  const redirect = await createNativeTransport(second.native, "ios");
  await expect(redirect.request("/api/v1/session")).rejects.toThrow();
});

test("native cancellation stops the OS request and exposes no sensitive bridge error", async () => {
  const { native } = bridge();
  const transport = await createNativeTransport(native, "ios");
  // Refresh is shared with concurrent callers; cancel the individual request.
  await transport.request("/api/v1/session");
  const cancelled: string[] = [];
  let started!: () => void;
  const waiting = new Promise<void>((resolve) => {
    started = resolve;
  });
  native.cancelRequest = async ({ requestId }) => {
    cancelled.push(requestId);
  };
  native.request = async () => {
    started();
    return new Promise(() => {});
  };
  const controller = new AbortController();
  const result = transport.request("/api/v1/session", {
    signal: controller.signal,
  });
  await waiting;
  controller.abort();
  await expect(result).rejects.toMatchObject({ name: "AbortError" });
  expect(cancelled).toHaveLength(1);
  const other = bridge();
  other.native.request = async () => {
    throw new Error("Authorization: secret");
  };
  const failing = await createNativeTransport(other.native, "ios");
  await expect(failing.request("/api/v1/session")).rejects.toThrow(
    "The private API request failed.",
  );
});
test("a native read rejected during password rotation retries with the replacement session", async () => {
  const { native, stored } = bridge();
  const transport = await createNativeTransport(native, "ios");
  await transport.request("/api/v1/session");
  const readStarted = Promise.withResolvers<void>();
  const passwordStarted = Promise.withResolvers<void>();
  const rejectOldRead = Promise.withResolvers<void>();
  const finishPassword = Promise.withResolvers<void>();
  const refreshStarted = Promise.withResolvers<void>();
  let refreshes = 0;
  let retriedWithReplacement = false;
  const json = (status: number, body: object) => ({
    status,
    headers: { "Content-Type": "application/json" },
    body: btoa(JSON.stringify(body)),
  });
  native.request = async ({ path, headers }) => {
    if (path.endsWith("/account/password")) {
      passwordStarted.resolve();
      await finishPassword.promise;
      return json(200, {
        native: {
          accessToken: "c".repeat(64),
          refreshToken: "d".repeat(64),
          accessExpiresUnix: Math.floor(Date.now() / 1000) + 300,
          sessionExpiresUnix: Math.floor(Date.now() / 1000) + 3600,
        },
      });
    }
    if (path.endsWith("/refresh")) {
      refreshes++;
      refreshStarted.resolve();
      return json(401, {});
    }
    if (headers.authorization === "Bearer " + "c".repeat(64)) {
      retriedWithReplacement = true;
      return json(200, {});
    }
    readStarted.resolve();
    await rejectOldRead.promise;
    return json(401, {});
  };
  const read = transport.request("/api/v1/menu");
  await readStarted.promise;
  const rotation = transport.request("/api/v1/account/password", {
    method: "PUT",
    body: "{}",
  });
  const results = Promise.allSettled([rotation, read]);
  await passwordStarted.promise;
  rejectOldRead.resolve();
  await Promise.race([refreshStarted.promise, Bun.sleep(50)]);
  finishPassword.resolve();
  expect((await results).map((result) => result.status)).toEqual([
    "fulfilled",
    "fulfilled",
  ]);
  expect(refreshes).toBe(0);
  expect(retriedWithReplacement).toBe(true);
  expect(stored()).toBe("d".repeat(64));
});

test.each(["ios", "android"] as const)("%s ordinary public sessions use their own storage and routes", async (platform) => {
  const { native, calls, stored } = bridge();
  native.configuration = async () => ({ platform, apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  let mode: { mode: "closed" | "reviewer" | "open"; revision?: number } = { mode: "closed" };
  const publicCredentials: { refresh: string | null } = { refresh: null };
  const ordinary = {
    ...native,
    async readPublicRefresh() { return { value: publicCredentials.refresh }; },
    async writePublicRefresh({ value }: { value: string | null }) { publicCredentials.refresh = value; },
  };
  ordinary.request = async (value) => {
    calls.push(value);
    const deadline = Math.floor(Date.now() / 1000);
    const payload = value.method === "POST"
      ? { native: { accessToken: "a".repeat(64), refreshToken: "b".repeat(64),
          accessExpiresUnix: deadline + 60, sessionExpiresUnix: deadline + 3600 } }
      : { user: { id: "41", accountInstance: "c".repeat(32) }, csrfToken: "" };
    return { status: 200, headers: { "content-type": "application/json" }, body: btoa(JSON.stringify(payload)) };
  };
  const transport = await createNativeTransport(ordinary, platform, () => mode);
  expect((await transport.request("/api/v1/session")).status).toBe(503);
  expect(calls).toHaveLength(0);

  mode = { mode: "open", revision: 3 };
  expect(await (await transport.request("/api/v1/session")).json()).toMatchObject({ user: { id: "41" } });
  expect(calls.map(x => x.path)).toEqual([
    "/api/native/v1/ordinary/session", "/api/native/v1/ordinary/session",
  ]);
  expect(calls[1].headers.authorization).toBe("Bearer " + "a".repeat(64));
  expect(publicCredentials.refresh).toBe("b".repeat(64));
  expect(stored()).toBeNull();

  const plan = "/planner-permissions/" + "a".repeat(32);
  expect((await transport.request("/api/v1" + plan + "/allow", { method: "POST", body: "{}" })).status).toBe(200);
  expect(calls.at(-1)?.path).toBe("/api/native/v1/ordinary" + plan + "/allow");

  const before = calls.length;
  mode = { mode: "closed" };
  expect((await transport.request("/api/v1/profile")).status).toBe(503);
  expect((await transport.request("/api/v1" + plan)).status).toBe(503);
  expect(calls).toHaveLength(before);
  mode = { mode: "open", revision: 5 };
  await transport.request("/api/v1/session");
  expect(calls[before].path).toBe("/api/native/v1/ordinary/refresh");
  expect(calls[before].headers.authorization).toBeUndefined();
});

test("a missing customer session after withdrawal reads fresh authority without repeating the request", async () => {
  const priorWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: new EventTarget() });
  const { native } = bridge();
  const calls: string[] = [];
  const publicBridge = {
    ...native,
    async configuration() {
      return { platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" } as const;
    },
    async readPublicRefresh() { return { value: null }; },
    async openExternal() {},
    async request({ path }: Parameters<NativeBridge["request"]>[0]) {
      calls.push(path);
      if (path === "/api/native/v1/identity-status") {
        const open = calls.length === 1;
        return { status: 200, headers: {}, body: btoa(JSON.stringify({
          active: open, mode: open ? "open" : "closed", revision: open ? 1 : 0,
        })) };
      }
      return { status: 404, headers: {}, body: "" };
    },
  };
  try {
    await installNativeIdentity(publicBridge, "public-app", true, "ios");
    const client = await createNativeTransport(publicBridge, "ios", publicNativeAdmission);
    await expect(client.request("/api/v1/session")).rejects.toThrow();
    expect(publicNativeAdmission().mode).toBe("closed");
    expect((await client.request("/api/v1/session")).status).toBe(503);
    expect(calls).toEqual([
      "/api/native/v1/identity-status",
      "/api/native/v1/ordinary/session",
      "/api/native/v1/identity-status",
    ]);
  } finally {
    await installNativeIdentity(publicBridge, "preview");
    if (priorWindow) Object.defineProperty(globalThis, "window", priorWindow);
    else Reflect.deleteProperty(globalThis, "window");
  }
});

test("an ordinary reply cannot re-enter after a public policy change", async () => {
  const { native } = bridge();
  native.configuration = async () => ({ platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  let mode: { mode: "closed" | "reviewer" | "open"; revision?: number } = { mode: "open", revision: 2 };
  let release!: () => void;
  let entered!: () => void;
  const started = new Promise<void>((resolve) => { entered = resolve; });
  const blocked = new Promise<void>((resolve) => { release = resolve; });
  let writes = 0;
  let path = "";
  const ordinary = {
    ...native,
    async readPublicRefresh() { return { value: null }; },
    async writePublicRefresh() { writes++; },
    async request(value: Parameters<NativeBridge["request"]>[0]) {
      path = value.path;
      entered();
      await blocked;
      const now = Math.floor(Date.now() / 1000);
      return { status: 200, headers: {}, body: btoa(JSON.stringify({
        native: { accessToken: "a".repeat(64), refreshToken: "b".repeat(64),
          accessExpiresUnix: now + 60, sessionExpiresUnix: now + 3600 },
      })) };
    },
  };
  const transport = await createNativeTransport(ordinary, "ios", () => mode);
  const pending = transport.request("/api/v1/session");
  await started;
  expect(path).toBe("/api/native/v1/ordinary/session");
  mode = { mode: "closed" };
  release();
  await expect(pending).rejects.toThrow();
  expect(writes).toBe(0);
});

test.each(["ios", "android"] as const)("%s ordinary deletion erases the public refresh and never uses the private store", async (platform) => {
  const { native, calls, stored } = bridge();
  native.configuration = async () => ({ platform, apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  const admission = { mode: "open", revision: 1 } as const;
  const credentials: { refresh: string | null } = { refresh: "b".repeat(64) };
  const ordinary = {
    ...native,
    async readPublicRefresh() { return { value: credentials.refresh }; },
    async writePublicRefresh({ value }: { value: string | null }) { credentials.refresh = value; },
    async request(request: Parameters<NativeBridge["request"]>[0]) {
      calls.push(request);
      const now = Math.floor(Date.now() / 1000);
      const body = request.path.endsWith("/refresh") ? {
        native: { accessToken: "a".repeat(64), refreshToken: "c".repeat(64),
          accessExpiresUnix: now + 60, sessionExpiresUnix: now + 3600 },
      } : { status: "deleted" };
      return { status: 200, headers: {}, body: btoa(JSON.stringify(body)) };
    },
  };
  const transport = await createNativeTransport(ordinary, platform, () => admission);
  expect((await transport.request("/api/v1/account/deletion", {
    method: "POST",
    body: '{"currentPassword":"fixture passphrase","confirmation":"DELETE"}',
    headers: { "idempotency-key": "d".repeat(32), Cookie: "mychef_session=private" },
  })).status).toBe(200);
  expect(calls.map(x => x.path)).toEqual([
    "/api/native/v1/ordinary/refresh", "/api/native/v1/ordinary/account/deletion",
  ]);
  expect(calls[1].headers.authorization).toBe("Bearer " + "a".repeat(64));
  expect(calls[1].headers.cookie).toBeUndefined();
  expect(credentials.refresh).toBeNull();
  expect(stored()).toBeNull();
});

test("ordinary mode cutoff before OS dispatch prevents sending the obsolete request", async () => {
  let admission: PublicNativeAdmission = { mode: "open", revision: 1 };
  let refresh: string | null = null;
  let dispatched = 0;
  const bridge: NativeBridge = {
    async configuration() { return { platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" }; },
    async readRefresh() { throw new Error("private store unexpectedly reached"); },
    async writeRefresh() { throw new Error("private store unexpectedly reached"); },
    async readPublicRefresh() { return { value: refresh }; },
    async writePublicRefresh({value}) { refresh = value; },
    async cancelRequest() {},
    async request({ path, method }) {
      if (path.endsWith("account/deletion")) dispatched++;
      const now = Math.floor(Date.now() / 1000);
      const data = path.endsWith("session") && method === "POST"
        ? { native: { accessToken: "a".repeat(64), refreshToken: "b".repeat(64), accessExpiresUnix: now+300, sessionExpiresUnix: now+3600 } }
        : { user: { id: "41", accountInstance: "a".repeat(32) }, csrfToken: "" };
      return { status: 200, headers: {}, body: btoa(JSON.stringify(data)) };
    },
  };
  const transport = await createNativeTransport(bridge, "ios", () => admission);
  expect((await transport.request("/api/v1/session")).ok).toBe(true);
  const started = Promise.withResolvers<void>();
  const continuing = Promise.withResolvers<void>();
  const original = Request.prototype.arrayBuffer;
  Request.prototype.arrayBuffer = async function () {
    if (this.url.endsWith("/account/deletion")) {
      started.resolve();
      await continuing.promise;
    }
    return original.call(this);
  };
  try {
    const waiting = transport.request("/api/v1/account/deletion", { method: "POST", body: '{"currentPassword":"fixture-only","confirmation":"DELETE"}' }).catch(() => undefined);
    await started.promise;
    admission = { mode: "closed" };
    continuing.resolve();
    await waiting;
    expect(dispatched).toBe(0);
  } finally {
    Request.prototype.arrayBuffer = original;
  }
});


test("ordinary sign-in protects saved Shopping across both account and incarnation changes", async () => {
  const { native } = bridge();
  native.configuration = async () => ({ platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  const ownerKey = "mychef.shopping.owner";
  const listKey = "mychef.shopping.list.41.2026-12-07";
  const pending = JSON.stringify({ queue: [{ id: "pending-fixture" }] });
  const accountInstance = "a".repeat(32);
  const entries = new Map([
    [ownerKey, JSON.stringify({ profile: { id: "41", accountInstance }, week: "2026-12-07" })],
    [listKey, pending],
  ]);
  let discarded = 0;
  const storage = {
    get length() { return entries.size; },
    key: (index: number) => [...entries.keys()][index] ?? null,
    getItem: (key: string) => entries.get(key) ?? null,
    setItem: (key: string, value: string) => { entries.set(key, value); },
    removeItem: (key: string) => { entries.delete(key); },
    async flush() {},
    async erase() { discarded++; entries.clear(); },
  };
  const credentials: { refresh: string | null } = { refresh: null };
  let user: { id: string; accountInstance: string } | null = null;
  let revocations = 0;
  native.readPublicRefresh = async () => ({ value: credentials.refresh });
  native.writePublicRefresh = async ({ value }) => { credentials.refresh = value; };
  native.request = async ({ path, headers }) => {
    if (path.endsWith("/logout")) {
      expect(headers.authorization).toBe("Bearer " + "c".repeat(64));
      revocations++;
      return { status: 204, headers: {}, body: "" };
    }
    const login = path.endsWith("/login");
    const now = Math.floor(Date.now() / 1000);
    const value = {
      ...(login ? { user } : {}),
      native: {
        accessToken: (login ? "c" : "a").repeat(64),
        refreshToken: (login ? "d" : "b").repeat(64),
        accessExpiresUnix: now + 60,
        sessionExpiresUnix: now + 3600,
      },
    };
    return { status: 200, headers: {}, body: btoa(JSON.stringify(value)) };
  };
  const admission = { mode: "open", revision: 1 } as const;
  const transport = await createNativeTransport(native, "ios", () => admission, async () => { setShoppingStorage(storage); });
  const signIn = () => transport.request("/api/v1/login", { method: "POST", body: "{}" });
  try {
    for (const other of [null, { id: "42", accountInstance }, { id: "41", accountInstance: "e".repeat(32) }]) {
      user = other;
      await expect(signIn()).rejects.toMatchObject({ code: "shopping_account_mismatch", status: 409 });
      expect(credentials.refresh).toBe("b".repeat(64));
      expect(entries.get(listKey)).toBe(pending);
    }
    expect(revocations).toBe(3);
    user = { id: "41", accountInstance };
    expect(await (await signIn()).json()).toEqual({ user });
    expect(credentials.refresh).toBe("d".repeat(64));
    expect(entries.get(listKey)).toBe(pending);
    expect(discarded).toBe(0);
  } finally {
    setShoppingStorage(null);
  }
});

const playTerms = [
  { interval: "monthly", priceMicros: 6_990_000 },
  { interval: "annual", priceMicros: 69_900_000 },
] as const;

function checkoutBridge() {
  const { native, calls } = bridge();
  native.configuration = async () => ({ platform: "android", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  native.readPublicRefresh = async () => ({ value: null });
  native.writePublicRefresh = async () => {};
  const request = native.request;
  const response = (value: unknown, owner?: string): Awaited<ReturnType<NativeBridge["request"]>> => ({
    status: 200,
    headers: owner ? { "content-type": "application/json", "x-mychef-user": owner } : { "content-type": "application/json" },
    body: btoa(JSON.stringify(value)),
  });
  native.request = async (input) => {
    if (input.path.endsWith("/offers")) {
      calls.push(input);
      const owner = input.headers.authorization === "Bearer " + "c".repeat(64) ? "42" : "41";
      return response({ currency: "EUR", offers: playTerms }, owner);
    }
    if (input.path.endsWith("/login")) {
      const now = Math.floor(Date.now() / 1000);
      return response({ user: { id: "42" }, native: {
        accessToken: "c".repeat(64), refreshToken: "d".repeat(64),
        accessExpiresUnix: now + 60, sessionExpiresUnix: now + 600,
      }});
    }
    return request(input);
  };
  return { native, calls };
}

test("Play checkout binds displayed terms to the bearer, owner and ordinary Android lane that read them", async () => {
  const { native, calls } = checkoutBridge();
  const starts: unknown[] = [];
  native.purchasePublicSubscription = async (input) => {
    starts.push(input);
    return { status: "pending" };
  };
  let admission: PublicNativeAdmission = { mode: "open", revision: 1 };
  const transport = await createNativeTransport(native, "android", () => admission);
  const read = transport.readNativeOffers!;
  await expect(read("42")).rejects.toThrow();
  const firstOwner = (await read("41"))!;
  expect(firstOwner.offers).toEqual(playTerms);
  await expect(firstOwner.purchase({ ...playTerms[0], priceMicros: 6_999_999 })).rejects.toThrow();
  expect(starts).toHaveLength(0);
  await transport.request("/api/v1/login", { method: "POST", body: "{}" });
  const secondOwner = (await read("42"))!;
  await expect(firstOwner.purchase(playTerms[0])).rejects.toThrow();
  expect(starts).toHaveLength(0);
  await expect(secondOwner.purchase(playTerms[0])).resolves.toBe("pending");
  await expect(secondOwner.purchase(playTerms[0])).rejects.toThrow();
  expect(starts).toEqual([{ ...playTerms[0], accessToken: "c".repeat(64) }]);
  expect(calls.at(-1)?.path).toBe("/api/native/v1/ordinary/billing/play/offers");
  const next = (await read("42"))!;
  admission = { mode: "reviewer", revision: 2 };
  expect(transport.readNativeOffers).toBeUndefined();
  await expect(next.purchase(playTerms[0])).rejects.toThrow();
  expect(starts).toHaveLength(1);
});

test("Play checkout cannot start during another account's sign-in or repeat an uncertain native request", async () => {
  const { native } = checkoutBridge();
  const original = native.request;
  let allowLogin!: () => void;
  let finishPurchase!: () => void;
  const loginRelease = new Promise<void>((resolve) => { allowLogin = resolve; });
  const purchaseRelease = new Promise<void>((resolve) => { finishPurchase = resolve; });
  native.request = async (input) => {
    if (input.path.endsWith("/login")) {
      await loginRelease;
      return { status: 401, headers: {}, body: "" };
    }
    return original(input);
  };
  let starts = 0;
  native.purchasePublicSubscription = async () => {
    starts++;
    await purchaseRelease;
    return { status: "pending" };
  };
  const admission: PublicNativeAdmission = { mode: "open", revision: 1 };
  const transport = await createNativeTransport(native, "android", () => admission);
  const read = transport.readNativeOffers!;
  const beforeLogin = (await read("41"))!;
  const login = transport.request("/api/v1/login", { method: "POST", body: "{}" });
  await expect(beforeLogin.purchase(playTerms[1])).rejects.toThrow();
  expect(starts).toBe(0);
  allowLogin();
  await login;
  const current = (await read("41"))!;
  const first = current.purchase(playTerms[1]);
  await expect(current.purchase(playTerms[1])).rejects.toThrow();
  expect(starts).toBe(1);
  const overlappingLogin = transport.request("/api/v1/login", { method: "POST", body: "{}" });
  await overlappingLogin;
  finishPurchase();
  await expect(first).rejects.toThrow();
  expect(starts).toBe(1);
});

test("App Store checkout uses dedicated native methods for the original ordinary owner", async () => {
  const { native, calls } = checkoutBridge();
  native.configuration = async () => ({ platform: "ios", apiOrigin: "https://mychef.dev", identityLane: "public-app" });
  let available = false;
  const ticket = "86c964de-3d4b-46e6-9cdf-0fa25a0e512d";
  const legacy: unknown[] = [];
  const starts: unknown[] = [];
  native.purchasePublicSubscription = async (input) => { legacy.push(input); return { status: "pending" }; };
  native.readPublicAppleOffers = async ({ accessToken }) => {
    const actualOwner = accessToken === "c".repeat(64) ? "42" : "41";
    return { terms: available ? { owner: actualOwner, ticket, currency: "EUR", offers: playTerms } : null };
  };
  native.purchasePublicAppleSubscription = async (input) => {
    starts.push(input);
    return { status: "pending" };
  };
  let admission: PublicNativeAdmission = { mode: "open", revision: 1 };
  const transport = await createNativeTransport(native, "ios", () => admission);
  expect(transport.readNativeOffers).toBeFunction();
  const read = transport.readNativeOffers!;
  await expect(read("41")).resolves.toBeNull();
  available = true;
  await expect(read("42")).rejects.toThrow();
  const firstOwner = (await read("41"))!;
  expect(firstOwner.store).toBe("apple");
  expect(firstOwner.offers).toEqual(playTerms);
  await expect(firstOwner.purchase({ ...playTerms[0], priceMicros: 6_999_999 })).rejects.toThrow();
  await transport.request("/api/v1/login", { method: "POST", body: "{}" });
  const secondOwner = (await read("42"))!;
  await expect(firstOwner.purchase(playTerms[0])).rejects.toThrow();
  await expect(secondOwner.purchase(playTerms[0])).resolves.toBe("pending");
  await expect(secondOwner.purchase(playTerms[0])).rejects.toThrow();
  expect(starts).toEqual([{ ...playTerms[0], accessToken: "c".repeat(64), owner: "42", ticket }]);
  expect(legacy).toEqual([]);
  expect(calls.some(({ path }) => path.includes("/billing/"))).toBe(false);
  const next = (await read("42"))!;
  admission = { mode: "reviewer", revision: 2 };
  expect(transport.readNativeOffers).toBeUndefined();
  await expect(next.purchase(playTerms[1])).rejects.toThrow();
  expect(starts).toHaveLength(1);
});
