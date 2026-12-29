import { APIError, clearSessionAuthority } from "./api";
import {
  installNativeIdentity,
  nativeIdentityEvent,
  nativeIdentityVerified,
  nativeIdentitySettledEvent,
  publicNativeAdmission,
  refreshNativeIdentity,
  type NativeIdentityLane,
  type PublicNativeAdmission,
} from "./native-app-identity";
import { discardReminderOpen, forgetReminderDevice, setReminderBridge, syncReminderDevice, type NativeReminderBridge } from "./reminder-device";
import {
  Capacitor,
  registerPlugin,
  type PluginListenerHandle,
} from "@capacitor/core";
import {
  NativeTransport,
  setPlatformTransport,
  type NativeOfferReader,
  type NativeStoreOffer,
  type PlatformTransport,
} from "./platform";
import { encodeNativeBytes, decodeNativeBytes } from "./native-bytes";
import { secureUUID } from "./secure-uuid";
import { isolateNativeBridge, type RawNativeBridge } from "./native-bridge";
import {
  installNativeRuntime,
  type NativeRuntimeBridge,
} from "./native-runtime";
import {
  clearPlatformMedia,
  createNativeMedia,
  setMediaPlatform,
  type NativeMediaBridge,
} from "./platform-media";
import {
  cachedOwner,
  forgetShoppingDevice,
  setShoppingStorage,
  type ShoppingStorage,
} from "./shopping-cache";
import {
  openNativeShoppingStorage,
  type NativeShoppingBridge,
  type NativeShoppingSnapshot,
} from "./native-shopping";

export type NativeRequest = {
  requestId: string;
  path: string;
  method: string;
  headers: Record<string, string>;
  body?: string;
};
type PublicShoppingStep =
  | { step: "inspect" }
  | { step: "commit"; receipt: string; generation: string; expected: NativeShoppingSnapshot | null; value: NativeShoppingSnapshot }
  | { step: "retire"; receipt: string };
type PublicNativeShoppingBridge = {
  readPublicShopping: NativeShoppingBridge["readShopping"];
  writePublicShopping: NativeShoppingBridge["writeShopping"];
  clearPublicShopping: NativeShoppingBridge["clearShopping"];
  pilotShoppingUpdate(input: { accessToken: string; requestId: string } & PublicShoppingStep): Promise<{
    value?: NativeShoppingSnapshot | null;
    receipt?: string;
    committedReceipt?: string;
    storageChanged?: boolean;
    generation?: string;
  }>;
};
type PublicShoppingUpdate = {
  owner: Pick<NativeShoppingSnapshot, "accountId" | "accountInstance">;
  accessToken: string;
  signal: AbortSignal;
  assertCurrent(): void;
};
type PreparePublicStorage = (
  admission: PublicNativeAdmission,
  update?: PublicShoppingUpdate,
) => Promise<void>;

export type NativeBridge = {
  configuration(): Promise<{ platform: string; apiOrigin: string; identityLane?: NativeIdentityLane }>;
  readRefresh(): Promise<{ value: string | null }>;
  purchasePublicSubscription?(input: NativeStoreOffer & { accessToken: string }): Promise<unknown>;
  readPublicAppleOffers?(input: { accessToken: string; owner: string }): Promise<unknown>;
  purchasePublicAppleSubscription?(input: NativeStoreOffer & { accessToken: string; owner: string; ticket: string }): Promise<unknown>;
  invalidatePublicAppleCheckout?(): Promise<unknown>;
  readPublicRefresh?(): Promise<{ value: string | null }>;
  writePublicRefresh?(input: { value: string | null; expected?: string }): Promise<void>;
  writeRefresh(value: { value: string | null }): Promise<void>;
  request(
    value: NativeRequest,
  ): Promise<{ status: number; headers: Record<string, string>; body: string }>;
  cancelRequest(value: { requestId: string }): Promise<void>;
};
const failure = () => new TypeError("The private API request failed.");
const aborted = () =>
  new DOMException("The request was cancelled.", "AbortError");
const requestHeaders = new Set([
  "accept",
  "content-type",
  "authorization",
  "idempotency-key",
  "x-mychef-analytics-revision",
  "if-match",
  "if-none-match",
]);
const responseHeaders = new Set([
  "content-type",
  "content-disposition",
  "date",
  "etag",
  "x-mychef-user",
  "retry-after",
]);

async function readNativeConfiguration(
  bridge: NativeBridge,
  platform: "ios" | "android",
) {
  let config: Awaited<ReturnType<NativeBridge["configuration"]>>;
  try {
    config = await bridge.configuration();
  } catch {
    throw failure();
  }
  const origin = new URL(config.apiOrigin);
  const lane = config.identityLane === undefined ? "preview" : config.identityLane;
  const privateOrigin = origin.hostname === "localhost" || /^[a-z0-9-]+\.tail[a-z0-9]+\.ts\.net$/.test(origin.hostname);
  const allowedOrigin = lane === "public-app"
    ? config.apiOrigin === "https://mychef.dev"
    : (lane === "preview" || lane === "app") && privateOrigin;
  if (config.platform !== platform || config.apiOrigin !== origin.origin || origin.protocol !== "https:" || !allowedOrigin)
    throw failure();
  return { origin, lane, platform };
}

export async function createNativeTransport(
  bridge: NativeBridge,
  platform: "ios" | "android",
  admission?: () => PublicNativeAdmission,
  prepareStorage?: PreparePublicStorage,
) {
  return transportForConfiguration(bridge, await readNativeConfiguration(bridge, platform), admission, prepareStorage);
}

function transportForConfiguration(
  bridge: NativeBridge,
  { origin, lane, platform }: Awaited<ReturnType<typeof readNativeConfiguration>>,
  admission?: () => PublicNativeAdmission,
  prepareStorage?: PreparePublicStorage,
): PlatformTransport {
  const send = nativeSender(bridge, origin);
  if (lane === "public-app")
    return admission ? publicTransport(bridge, platform, send, admission, prepareStorage) : nativeReviewerTransport(send);
  return new NativeTransport({
    platform,
    onForget() {
      return Promise.all([clearPlatformMedia(), forgetShoppingDevice(), forgetReminderDevice()]).then(
        () => undefined,
      );
    },
    async beforeAccount(user) {
      await Promise.all([clearPlatformMedia(), forgetReminderDevice()]);
      const saved = cachedOwner()?.profile;
      const next = user as { id?: unknown; accountInstance?: unknown } | null;
      if (
        saved &&
        (saved.id !== next?.id ||
          saved.accountInstance !== next?.accountInstance)
      )
        await forgetShoppingDevice();
    },
    credentials: {
      async read() {
        const result = await bridge.readRefresh();
        if (
          result.value !== null &&
          (typeof result.value !== "string" ||
            !/^[a-f0-9]{64}$/.test(result.value))
        )
          throw failure();
        return result.value;
      },
      write: (value) => bridge.writeRefresh({ value }),
    },
    send,
  });
}

function publicTransport(
  bridge: NativeBridge,
  platform: "ios" | "android",
  send: ReturnType<typeof nativeSender>,
  admission: () => PublicNativeAdmission,
  prepareStorage?: PreparePublicStorage,
): PlatformTransport {
  const reviewer = nativeReviewerTransport(send);
  const purchase = platform === "android" ? bridge.purchasePublicSubscription
    : bridge.readPublicAppleOffers && bridge.purchasePublicAppleSubscription;
  let snapshot: PublicNativeAdmission | undefined;
  let ordinary: NativeTransport | undefined;
  const select = (current: PublicNativeAdmission) => {
    if (snapshot !== current) {
      if (ordinary && platform === "ios") void bridge.invalidatePublicAppleCheckout?.().catch(() => undefined);
      ordinary?.cancelLoginTransfer();
      snapshot = current;
      ordinary = undefined;
    }
    if (current.mode === "reviewer") return reviewer;
    if (current.mode !== "open" || !current.revision) return;
    if (!ordinary) {
      const currentPolicy = () => {
        if (admission() !== current) throw failure();
      };
      ordinary = new NativeTransport({
        platform,
        readAppleOffers: platform === "ios" && bridge.readPublicAppleOffers
          ? async (accessToken, owner) => {
              currentPolicy();
              const terms = await bridge.readPublicAppleOffers!({ accessToken, owner });
              currentPolicy();
              return terms;
            }
          : undefined,
        purchaseNative: purchase && (async (accessToken, owner, offer, ticket) => {
          currentPolicy();
          const input = { accessToken, interval: offer.interval, priceMicros: offer.priceMicros };
          let response: unknown;
          if (platform === "ios") {
            if (!ticket) throw failure();
            response = await bridge.purchasePublicAppleSubscription!({ ...input, owner, ticket });
          } else {
            response = await bridge.purchasePublicSubscription!(input);
          }
          currentPolicy();
          if (!response || typeof response !== "object" || Object.keys(response).length !== 1 ||
              !("status" in response) || (response.status !== "pending" && response.status !== "refused")) throw failure();
          return response.status;
        }),
        async onForget() {
          await Promise.all([forgetReminderDevice(), platform === "ios" && bridge.invalidatePublicAppleCheckout?.()]);
        },
        async beforeAccount(user, freshLogin) {
          currentPolicy();
          if (freshLogin) await forgetReminderDevice();
          currentPolicy();
          if (!prepareStorage) return;
          const saved = cachedOwner()?.profile;
          const next = user as { id?: unknown; accountInstance?: unknown } | null;
          if (saved && (!next || saved.id !== next.id || saved.accountInstance !== next.accountInstance)) {
            discardReminderOpen();
            throw new APIError(
              "Sign in to the saved account to recover your Shopping changes, or sign out to switch accounts.",
              "shopping_account_mismatch",
              409,
            );
          }
          if (freshLogin && typeof next?.id === "string" && /^[0-9]{1,20}$/.test(next.id) &&
            typeof next.accountInstance === "string" && /^[a-f0-9]{32}$/.test(next.accountInstance)) {
            const assertCurrent = () => {
              currentPolicy();
              freshLogin.assertCurrent();
            };
            assertCurrent();
            await prepareStorage(current, {
              owner: { accountId: next.id, accountInstance: next.accountInstance },
              accessToken: freshLogin.accessToken,
              signal: freshLogin.signal,
              assertCurrent,
            });
            assertCurrent();
          }
        },
        credentials: {
          async read() {
            currentPolicy();
            if (!bridge.readPublicRefresh) throw failure();
            const { value } = await bridge.readPublicRefresh();
            currentPolicy();
            if (value !== null && (typeof value !== "string" || !/^[a-f0-9]{64}$/.test(value))) throw failure();
            return value;
          },
          async write(value) {
            currentPolicy();
            if (!bridge.writePublicRefresh) throw failure();
            await bridge.writePublicRefresh({ value });
            currentPolicy();
          },
          async clearExact(expected) {
            if (!bridge.writePublicRefresh) throw failure();
            await bridge.writePublicRefresh({ value: null, expected });
          },
        },
        async send(path, options) {
          currentPolicy();
          const response = await send(
            path.replace("/api/native/v1/", "/api/native/v1/ordinary/"),
            options,
            currentPolicy,
          );
          currentPolicy();
          // A withdrawn customer can hit the reviewer listener before the next
          // status poll. Only a fresh identity decision can change the lane.
          const missingSession = response.status === 404 &&
            (path === "/api/native/v1/session" || path === "/api/native/v1/refresh");
          if ((response.status === 403 || missingSession) && publicNativeAdmission() === current) {
            await refreshNativeIdentity();
            currentPolicy();
          }
          return response;
        },
      });
    }
    return ordinary;
  };
  return {
    native: true,
    get readNativeOffers(): NativeOfferReader | undefined {
      const current = admission();
      if (!purchase || current.mode !== "open" || !current.revision) return undefined;
      const checkPolicy = () => { if (admission() !== current) throw failure(); };
      return async (owner, signal) => {
        checkPolicy();
        const read = select(current)?.readNativeOffers;
        if (!read) throw failure();
        const plans = await read(owner, signal);
        checkPolicy();
        return plans && {
          store: plans.store,
          offers: plans.offers,
          async purchase(offer) {
            checkPolicy();
            const outcome = await plans.purchase(offer);
            checkPolicy();
            return outcome;
          },
        };
      };
    },
    get completeServerLogout() {
      const current = admission();
      const complete = reviewer.completeServerLogout;
      if (current.mode !== "reviewer" || !complete) return undefined;
      return async () => {
        if (admission() !== current) throw failure();
        await complete();
        if (admission() !== current) throw failure();
      };
    },
    async forget() {
      discardReminderOpen();
      await select(admission())?.forget();
    },
    async request(path, options) {
      const current = admission();
      const selected = select(current);
      if (!selected) return new Response(null, { status: 503 });
      if (current.mode === "open" && prepareStorage) {
        await prepareStorage(current);
        if (admission() !== current) throw failure();
      }
      const response = await selected.request(path, options);
      if (admission() !== current) throw failure();
      return response;
    },
  };
}

function nativeSender(bridge: NativeBridge, origin: URL) {
  return async (path: string, options: RequestInit, authorize?: () => void): Promise<Response> => {
  if (options.signal?.aborted) throw aborted();
  const url = new URL(path, origin);
  if (
    !path.startsWith("/api/native/v1/") ||
    url.origin !== origin.origin ||
    url.pathname !== path.split("?")[0] ||
    /[\\#\r\n]|%2e|%2f|%5c/i.test(path)
  )
    throw failure();
  const request = new Request(url, options);
  const headers: Record<string, string> = {};
  request.headers.forEach((value, key) => {
    if (requestHeaders.has(key)) headers[key] = value;
  });
  const data =
    options.body == null
      ? null
      : new Uint8Array(await request.arrayBuffer());
  if (data && data.length > 24 * 1024 * 1024) throw failure();
  if (options.signal?.aborted) throw aborted();
  const requestId = secureUUID();
  let onAbort!: () => void;
  const interrupted = new Promise<never>((_, reject) => {
    onAbort = () => {
      void bridge.cancelRequest({ requestId }).catch(() => undefined);
      reject(aborted());
    };
    options.signal?.addEventListener("abort", onAbort, { once: true });
  });
  try {
    const input = {
      requestId,
      path,
      method: request.method,
      headers,
      ...(data?.length ? { body: encodeNativeBytes(data) } : {}),
    };
    authorize?.();
    const raw = await Promise.race([bridge.request(input), interrupted]);
    if (options.signal?.aborted) throw aborted();
    if (
      !Number.isInteger(raw.status) ||
      raw.status < 200 ||
      raw.status > 599 ||
      (raw.status >= 300 && raw.status < 400)
    )
      throw failure();
    const safe: Record<string, string> = {};
    for (const [key, value] of Object.entries(raw.headers))
      if (responseHeaders.has(key.toLowerCase())) safe[key] = value;
    const bytes = decodeNativeBytes(raw.body, 32 * 1024 * 1024);
    return new Response(
      [204, 205, 304].includes(raw.status) ? null : bytes,
      { status: raw.status, headers: safe },
    );
  } catch (error) {
    if (options.signal?.aborted) throw aborted();
    throw failure();
  } finally {
    options.signal?.removeEventListener("abort", onAbort);
  }
  };
}

const reviewerPrefix = "/api/native/v1/reviewer/";

function nativeReviewerTransport(send: ReturnType<typeof nativeSender>): PlatformTransport {
  const jsonHeaders = { accept: "application/json", "content-type": "application/json" };
  const sessionResponse = (user: unknown) => new Response(JSON.stringify({ user, csrfToken: "" }), {
    headers: { "content-type": "application/json" },
  });
  const profile = async (signal?: AbortSignal | null, confirmingLogin = false) => {
    const response = await send(reviewerPrefix + "profile", { headers: { accept: "application/json" }, signal });
    if (!confirmingLogin && (response.status === 401 || response.status === 403))
      return sessionResponse(null);
    if (!response.ok) return response;
    const user = await response.json();
    if (!user || typeof user.id !== "string" || !/^[1-9][0-9]*$/.test(user.id) ||
        typeof user.accountInstance !== "string" || !/^[a-f0-9]{32}$/.test(user.accountInstance))
      throw failure();
    return sessionResponse(user);
  };
  const logout = (signal?: AbortSignal | null) => send(reviewerPrefix + "logout", { method: "POST", signal });
  let revocation: Promise<void> | undefined;
  let remoteLogoutPending = false;
  let signingIn = false;
  let revision = 0;
  const completeServerLogout = () => {
    if (revocation) return revocation;
    revision++;
    remoteLogoutPending = true;
    const attempt = logout().then((response) => {
      // The native bridge reports 410 only after the maximum lifetime of this exact grant.
      if (response.status !== 204 && response.status !== 410) throw failure();
      remoteLogoutPending = false;
    });
    revocation = attempt;
    void attempt.catch(() => { if (revocation === attempt) revocation = undefined; });
    return attempt;
  };
  async function signIn(body: string, signal?: AbortSignal | null) {
    if (signingIn) throw failure();
    signingIn = true;
    try {
      if (remoteLogoutPending) await completeServerLogout();
      if (signal?.aborted) throw aborted();
      revocation = undefined;
      const attempt = ++revision;
      const issued = await send(reviewerPrefix + "login", { method: "POST", headers: jsonHeaders, body, signal });
      if (attempt !== revision) throw aborted();
      if (!issued.ok) return issued;

      // Sign-in is complete only after the new native grant yields a valid
      // profile. Withdraw that grant before allowing another login attempt.
      let checked: Response;
      try {
        checked = await profile(signal, true);
      } catch (error) {
        if (attempt === revision) await completeServerLogout().catch(() => undefined);
        throw error;
      }
      if (attempt !== revision) throw aborted();
      if (!checked.ok) await completeServerLogout().catch(() => undefined);
      return checked;
    } finally {
      signingIn = false;
    }
  }

  return {
    native: true,
    completeServerLogout,
    async forget() { void completeServerLogout().catch(() => undefined); },
    async request(path, options = {}) {
      const method = options.method ?? "GET";
      if (path === "/api/v1/session" && method === "GET") return profile(options.signal);
      if (path === "/api/v1/logout" && method === "POST") return logout(options.signal);
      if (path === "/api/v1/login" && method === "POST" && typeof options.body === "string")
        return signIn(options.body, options.signal);
      if (!reviewerCoreRoute(path, method)) return new Response(null, { status: 404 });
      const reply = await send("/api/native/v1/" + path.slice("/api/v1/".length), {
        method, signal: options.signal,
        headers: method === "PUT" ? jsonHeaders : { accept: "application/json" },
        ...(method === "PUT" ? { body: options.body } : {}),
      });
      return reply.status === 403 ? new Response(null, { status: 401 }) : reply;
    },
  };
}

function reviewerCoreRoute(path: string, method: string): boolean {
  if (/^\/api\/v1\/shopping\/\d{4}-\d{2}-\d{2}$/.test(path))
    return method === "GET" || method === "PUT";
  const raw = path.slice("/api/v1/menus?".length);
  if (method !== "GET" || !path.startsWith("/api/v1/menus?") || raw.length > 128 || !/^[a-z0-9=&-]+$/.test(raw)) return false;
  const entries = [...new URLSearchParams(raw)];
  return new Set(entries.map(([name]) => name)).size === entries.length &&
    entries.every(([name]) => ["from", "to", "limit", "offset"].includes(name));
}

function openReviewerShoppingMemory() {
  const values = new Map<string, string>();
  return {
    get length() { return values.size; },
    key(index: number) { return Array.from(values.keys())[index] ?? null; },
    getItem(key: string) { return values.get(key) ?? null; },
    setItem(key: string, value: string) { values.set(key, value); },
    removeItem(key: string) { values.delete(key); },
    async flush() {},
    async erase() { values.clear(); },
  };
}

const startupReferences = {
  configuration: "MYC-01",
  storage: "MYC-02",
  shopping: "MYC-03",
  device: "MYC-04",
} as const;
type StartupStep = keyof typeof startupReferences;

export class NativeStartupError extends Error {
  readonly reference: (typeof startupReferences)[StartupStep];
  constructor(step: StartupStep) {
    super("MyChef could not open securely.");
    this.reference = startupReferences[step];
  }
}

export async function runNativeStartupStep<T>(
  step: StartupStep,
  run: () => Promise<T> | T,
): Promise<T> {
  try {
    return await run();
  } catch {
    // The reference can be shared with support; native details must never surface.
    throw new NativeStartupError(step);
  }
}

export async function initializeNativePlatform() {
  if (!Capacitor.isNativePlatform()) return false;
  const platform = await runNativeStartupStep("configuration", () => {
    const platform = Capacitor.getPlatform();
    if (
      (platform !== "ios" && platform !== "android") ||
      !Capacitor.isPluginAvailable("MyChefNative")
    )
      throw failure();
    return platform;
  });
  const raw = registerPlugin<
    RawNativeBridge & {
      addListener(
        event: "runtime",
        wake: () => void,
      ): Promise<PluginListenerHandle>;
    }
  >("MyChefNative");
  const bridge = isolateNativeBridge<
    NativeBridge &
      NativeShoppingBridge &
      PublicNativeShoppingBridge &
      NativeMediaBridge &
      NativeRuntimeBridge &
      NativeReminderBridge
  >(raw);
  const config = await runNativeStartupStep("configuration", () =>
    readNativeConfiguration(bridge, platform),
  );
  const { lane, origin } = config;
  const reviewerClient = lane === "public-app";
  let prepareStorage: PreparePublicStorage | undefined;
  await installNativeIdentity(bridge, lane, reviewerClient, platform);
  if (lane !== "public-app") {
    const stored = await runNativeStartupStep("storage", async () => {
      const stored = await bridge.readRefresh();
      if (stored.value !== null && (typeof stored.value !== "string" || !/^[a-f0-9]{64}$/.test(stored.value)))
        throw failure();
      return stored;
    });
    await runNativeStartupStep("shopping", async () => {
      if (stored.value === null && lane === "preview") await bridge.clearShopping();
      setShoppingStorage(await openNativeShoppingStorage(bridge));
    });
    setMediaPlatform(createNativeMedia(bridge));
    setReminderBridge(bridge);
  } else if (reviewerClient) {
    let ordinaryStorage: Promise<ShoppingStorage> | undefined;
    let prepared: PublicNativeAdmission | undefined;
    let previous: PublicNativeAdmission | undefined;
    let verifiedReminderRevision: number | undefined;
    let activePolicy = new AbortController();
    const vault: NativeShoppingBridge = {
      readShopping: () => bridge.readPublicShopping(),
      writeShopping: (input) => bridge.writePublicShopping(input),
      clearShopping: () => bridge.clearPublicShopping(),
    };
    const syncPublicMode = () => {
      const current = publicNativeAdmission();
      setReminderBridge(current.mode === "open" ? bridge : null);
      if (nativeIdentityVerified()) {
        const revision = current.mode === "open" ? current.revision : undefined;
        if (verifiedReminderRevision !== undefined && verifiedReminderRevision !== revision) {
          discardReminderOpen();
          void forgetReminderDevice(bridge);
        }
        verifiedReminderRevision = revision;
      }
      if (current === previous) return;
      if (previous?.mode === "open" && platform === "ios")
        void bridge.invalidatePublicAppleCheckout?.().catch(() => undefined);
      previous = current;
      activePolicy.abort();
      activePolicy = new AbortController();
      ordinaryStorage = undefined;
      prepared = undefined;
      clearSessionAuthority();
      if (current.mode !== "closed") setShoppingStorage(openReviewerShoppingMemory());
    };
    prepareStorage = async (current, update) => {
      if (!update && prepared === current) return;
      ordinaryStorage ??= openNativeShoppingStorage(vault).catch((error: unknown) => {
        ordinaryStorage = undefined;
        throw error;
      });
      let storage = await ordinaryStorage;
      if (update) {
        await storage.flush();
        update.assertCurrent();
        const { accessToken, owner, assertCurrent, signal } = update;
        const policySignal = activePolicy.signal;
        const run = async (input: PublicShoppingStep) => {
          assertCurrent();
          if (signal.aborted || policySignal.aborted) throw aborted();
          const requestId = secureUUID();
          let cancel!: () => void;
          const interrupted = new Promise<never>((_, reject) => {
            cancel = () => {
              void bridge.cancelRequest({ requestId }).catch(() => undefined);
              reject(aborted());
            };
          });
          signal.addEventListener("abort", cancel, { once: true });
          policySignal.addEventListener("abort", cancel, { once: true });
          try {
            return await Promise.race([bridge.pilotShoppingUpdate({ ...input, accessToken, requestId }), interrupted]);
          } finally {
            signal.removeEventListener("abort", cancel);
            policySignal.removeEventListener("abort", cancel);
          }
        };
        const inspection = await run({ step: "inspect" }).catch((error: unknown) => {
          ordinaryStorage = undefined;
          prepared = undefined;
          throw error;
        });
        assertCurrent();
        if (inspection.storageChanged) {
          ordinaryStorage = undefined;
          prepared = undefined;
        }
        if (inspection.value || inspection.committedReceipt) {
          const source = inspection.value ?? null;
          const receipt = source ? inspection.receipt : inspection.committedReceipt;
          if ((source && inspection.committedReceipt) || !receipt || !/^[a-f0-9]{64}$/.test(receipt)) throw failure();
          storage = await openNativeShoppingStorage(vault, {
            owner, source, receipt, assertCurrent,
            async commit(input) {
              const { generation } = await run({ step: "commit", receipt, ...input });
              if (!generation) throw failure();
              return { generation };
            },
            async retire(committed) {
              await run({ step: "retire", receipt: committed });
            },
          }).catch((error: unknown) => {
            ordinaryStorage = undefined;
            prepared = undefined;
            throw error;
          });
          assertCurrent();
          ordinaryStorage = Promise.resolve(storage);
        } else if (inspection.storageChanged) {
          storage = await openNativeShoppingStorage(vault);
          assertCurrent();
          ordinaryStorage = Promise.resolve(storage);
        }
      }
      if (publicNativeAdmission() !== current) throw failure();
      if (prepared !== current || update) {
        setShoppingStorage(storage);
        prepared = current;
      }
    };
    setShoppingStorage(openReviewerShoppingMemory());
    syncPublicMode();
    window.addEventListener(nativeIdentityEvent, syncPublicMode);
    window.addEventListener(nativeIdentitySettledEvent, syncPublicMode);
  }
  setPlatformTransport(transportForConfiguration(bridge, config, publicNativeAdmission, prepareStorage));
  await runNativeStartupStep("device", async () =>
    installNativeRuntime(
      bridge,
      origin.origin,
      (wake) => raw.addListener("runtime", () => {
        wake();
        void syncReminderDevice().catch(() => undefined);
      }),
    ),
  );
  return true;
}
