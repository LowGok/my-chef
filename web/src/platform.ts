import type { components } from "./api.generated";

type NativeTokens = components["schemas"]["NativeTokens"];
export type NativeCredentialStore = {
  read(): Promise<string | null>;
  write(refresh: string | null): Promise<void>;
  clearExact?(refresh: string): Promise<void>;
};
export type NativeStoreOffer = Readonly<{
  interval: "monthly" | "annual";
  priceMicros: number;
}>;
export type NativeCheckout = (offer: NativeStoreOffer) => Promise<"pending" | "refused">;
export type NativeStoreOffers = Readonly<{
  store: "apple" | "play";
  offers: readonly NativeStoreOffer[];
  purchase: NativeCheckout;
}>;
export type NativeOfferReader = (owner: string, signal?: AbortSignal) => Promise<NativeStoreOffers | null>;

export function isNativeStoreOffer(value: unknown): value is NativeStoreOffer {
  return typeof value === "object" && value !== null &&
    "interval" in value && (value.interval === "monthly" || value.interval === "annual") &&
    "priceMicros" in value && typeof value.priceMicros === "number" &&
    Number.isInteger(value.priceMicros) && value.priceMicros >= 10_000 &&
    value.priceMicros <= 2_147_483_647 && value.priceMicros % 10_000 === 0;
}

export type PlatformTransport = {
  readonly native: boolean;
  request(path: string, options?: RequestInit): Promise<Response>;
  forget(): Promise<void>;
  completeServerLogout?(): Promise<void>;
  readonly readNativeOffers?: NativeOfferReader;
};
type NativeOptions = {
  platform: "ios" | "android";
  previewBilling?: boolean;
  credentials: NativeCredentialStore;
  send(path: string, options: RequestInit): Promise<Response>;
  now?: () => number;
  purchaseNative?(accessToken: string, owner: string, offer: NativeStoreOffer, ticket?: string): ReturnType<NativeCheckout>;
  readAppleOffers?(accessToken: string, owner: string): Promise<unknown>;
  onForget?(): Promise<void>;
  beforeAccount?(
    user: unknown,
    freshLogin?: { accessToken: string; signal: AbortSignal; assertCurrent(): void },
  ): Promise<void>;
};

let selected: PlatformTransport | null = null;
let erasing: Promise<void> = Promise.resolve();
export function setPlatformTransport(value: PlatformTransport | null) {
  selected = value;
}
export const isNativeTransport = () => selected?.native === true;
export function platformRequest(path: string, options: RequestInit = {}) {
  return selected ? selected.request(path, options) : fetch(path, options);
}
export function nativeOfferReader(): NativeOfferReader | undefined {
  const transport = selected;
  const read = transport?.readNativeOffers;
  if (!read) return undefined;
  return async (owner, signal) => {
    if (selected !== transport) throw stale();
    const result = await read(owner, signal);
    if (selected !== transport) throw stale();
    return result && {
      store: result.store,
      offers: result.offers,
      async purchase(offer) {
        if (selected !== transport) throw stale();
        const outcome = await result.purchase(offer);
        if (selected !== transport) throw stale();
        return outcome;
      },
    };
  };
}
export function forgetPlatformSession() {
  // Implementations fence old responses synchronously, before asynchronous
  // protected-store cleanup. A storage fault remains a fail-closed barrier.
  erasing = selected?.forget() ?? Promise.resolve();
  void erasing.catch(() => undefined);
}
export const completePlatformErasure = () => erasing;
export async function completeExplicitPlatformLogout(): Promise<boolean> {
  const transport = selected;
  if (!transport?.completeServerLogout) return false;
  await transport.completeServerLogout();
  return true;
}

export class PlatformStorageError extends Error {
  constructor() {
    super("Protected device storage is unavailable.");
  }
}
class NativeResponse extends Error {
  constructor(readonly response: Response) {
    super("Native session request was rejected.");
  }
}
const passwordPath = "/api/v1/account/password";
const mutations = new Set([
  "/api/v1/login",
  "/api/v1/register",
  passwordPath,
  "/api/v1/email/verification/confirm",
]);
const stale = () =>
  new DOMException("The account session changed.", "AbortError");

function nativePath(path: string): string {
  if (
    !path.startsWith("/api/v1/") ||
    /[\\\r\n#]/.test(path) ||
    /%2f|%5c|%2e/i.test(path.split("?")[0])
  )
    throw new TypeError("Only app API paths are permitted.");
  const url = new URL(path, "https://app.invalid");
  if (url.pathname !== path.split("?")[0])
    throw new TypeError("API traversal is not permitted.");
  return "/api/native/v1/" + path.slice("/api/v1/".length);
}
function readTokens(value: unknown): NativeTokens {
  const token = value as NativeTokens | null;
  if (
    !token ||
    typeof token.accessToken !== "string" ||
    typeof token.refreshToken !== "string" ||
    !/^[0-9a-f]{64}$/.test(token.accessToken) ||
    !/^[0-9a-f]{64}$/.test(token.refreshToken) ||
    token.accessToken === token.refreshToken ||
    !Number.isSafeInteger(token.accessExpiresUnix) ||
    !Number.isSafeInteger(token.sessionExpiresUnix) ||
    token.accessExpiresUnix <= 0 ||
    token.accessExpiresUnix > token.sessionExpiresUnix
  )
    throw new TypeError("The native session response is invalid.");
  return token;
}

export class NativeTransport implements PlatformTransport {
  readonly native = true;
  #access: string | null = null;
  #deadline = 0;
  #epoch = 0;
  #work: Promise<void> | null = null;
  #loginTransfer: AbortController | null = null;
  #loginAttempt = 0;
  #passwordChange: Promise<Response> | null = null;
  #accountChanges = 0;
  #accountRevision = 0;
  #purchaseInFlight = false;
  #storage: Promise<void> = Promise.resolve();
  #barrier: Promise<void> = Promise.resolve();
  #fault = false;
  #now: () => number;
  constructor(private readonly options: NativeOptions) {
    this.#now = options.now ?? Date.now;
  }
  #serial<T>(work: () => Promise<T>): Promise<T> {
    const task = this.#storage.then(work);
    this.#storage = task.then(
      () => undefined,
      () => undefined,
    );
    return task;
  }
  async #read(): Promise<string | null> {
    try {
      return await this.options.credentials.read();
    } catch {
      this.#fault = true;
      throw new PlatformStorageError();
    }
  }
  async #write(value: string | null): Promise<void> {
    try {
      await this.options.credentials.write(value);
    } catch {
      this.#fault = true;
      throw new PlatformStorageError();
    }
  }
  #check(epoch: number) {
    if (epoch !== this.#epoch) throw stale();
  }
  #send(path: string, options: RequestInit = {}, access: string | null = null) {
    const headers = new Headers(options.headers);
    for (const name of [
      "Authorization",
      "Cookie",
      "Cookie2",
      "X-CSRF-Token",
      "Origin",
    ])
      headers.delete(name);
    if (access) headers.set("Authorization", "Bearer " + access);
    if (options.body && !(options.body instanceof FormData))
      headers.set("Content-Type", "application/json");
    return this.options.send(path, {
      ...options,
      headers,
      credentials: "omit",
      redirect: "error",
      cache: "no-store",
    });
  }
  async #accept(tokens: NativeTokens, response: Response, epoch: number, authorize?: () => void) {
    this.#check(epoch);
    await this.#serial(async () => {
      this.#check(epoch);
      authorize?.();
      await this.#write(tokens.refreshToken);
      this.#check(epoch);
      authorize?.();
      this.#access = tokens.accessToken;
      const serverDate = Date.parse(response.headers.get("Date") ?? "");
      const base = Number.isFinite(serverDate) ? serverDate : this.#now();
      this.#deadline =
        this.#now() +
        Math.max(0, Math.min(300_000, tokens.accessExpiresUnix * 1000 - base));
    });
  }
  async #discardInterruptedLogin(tokens: NativeTokens) {
    try {
      await this.#serial(async () => {
        if (this.#access === tokens.accessToken) {
          this.#access = null;
          this.#deadline = 0;
        }
        if (this.options.credentials.clearExact) {
          await this.options.credentials.clearExact(tokens.refreshToken);
        } else if (await this.#read() === tokens.refreshToken) {
          await this.#write(null);
        }
      });
    } catch {
      this.#fault = true;
    }
  }
  async #revoke(access: string | null, refresh: string | null) {
    try {
      if (access) {
        const response = await this.#send(
          "/api/native/v1/logout",
          { method: "POST", body: "{}" },
          access,
        );
        if (response.ok) return;
      }
      if (refresh) {
        // Expired access can still be revoked using protected refresh authority.
        // A consumed refresh revokes its family at the server instead.
        const response = await this.#send("/api/native/v1/refresh", {
          method: "POST",
          body: JSON.stringify({ refreshToken: refresh }),
        });
        if (!response.ok) return;
        const next = readTokens((await response.json()).native);
        await this.#send(
          "/api/native/v1/logout",
          { method: "POST", body: "{}" },
          next.accessToken,
        );
      }
    } catch {
      // Local erasure still completes offline. No revocation credential is
      // retained for a future background attempt or used to restore sign-in.
    }
  }
  async forget(revoke = true): Promise<void> {
    const access = this.#access;
    this.#epoch++;
    this.cancelLoginTransfer();
    this.#access = null;
    this.#deadline = 0;
    this.#work = null;
    const erase = this.options.onForget?.() ?? Promise.resolve();
    void erase.catch(() => undefined);
    const clear = this.#serial(async () => {
      let refresh: string | null = null;
      try {
        refresh = await this.#read();
      } catch {
        /* Erasure can succeed even when reading fails. */
      }
      await this.#write(null);
      this.#fault = false;
      return refresh;
    });
    this.#barrier = Promise.all([clear, erase]).then(() => undefined);
    void this.#barrier.catch(() => undefined);
    const refresh = await clear;
    await erase;
    if (revoke) void this.#revoke(access, refresh);
  }
  cancelLoginTransfer() {
    this.#loginTransfer?.abort();
    this.#loginTransfer = null;
  }
  async #exchange(epoch: number) {
    this.#check(epoch);
    const refresh = await this.#serial(() => this.#read());
    this.#check(epoch);
    const path = refresh ? "/api/native/v1/refresh" : "/api/native/v1/session";
    const response = await this.#send(path, {
      method: "POST",
      body: JSON.stringify(
        refresh
          ? { refreshToken: refresh }
          : { platform: this.options.platform },
      ),
    });
    const body = response.ok ? await response.clone().json() : null;
    if (epoch !== this.#epoch) {
      if (body?.native) {
        const token = readTokens(body.native);
        await this.#revoke(token.accessToken, token.refreshToken);
      }
      throw stale();
    }
    if (!response.ok) {
      if (refresh && response.status===403 && (await response.clone().json().catch(()=>null))?.error?.code==="native_identity_reauthenticate") {
        await this.#serial(async()=>{this.#check(epoch);await this.#write(null);this.#access=null;this.#deadline=0;});
      }
      if (response.status === 401) await this.forget(false);
      throw new NativeResponse(response);
    }
    await this.#accept(readTokens(body.native), response, epoch);
  }
  async #credentials(epoch: number, force = false) {
    await this.#barrier;
    this.#check(epoch);
    if (this.#fault) throw new PlatformStorageError();
    if (!force && this.#access && this.#deadline > this.#now() + 15_000) return;
    if (this.#work) return this.#work;
    const task = this.#exchange(epoch).finally(() => {
      if (this.#work === task) this.#work = null;
    });
    this.#work = task;
    await task;
  }
  async #discardLateSession(path: string, response: Response) {
    if (!response.ok || !mutations.has(path)) return;
    try {
      const value = await response.clone().json();
      if (value.native) {
        const tokens = readTokens(value.native);
        await this.#revoke(tokens.accessToken, tokens.refreshToken);
      }
    } catch {
      // No late credential is installed or exposed to the shared interface.
    }
  }
  async #request(
    path: string,
    options: RequestInit,
    recoverSession: boolean,
  ): Promise<Response> {
    const target = nativePath(path);
    const pathname = path.split("?")[0];
    const epoch = this.#epoch;
    if (options.signal?.aborted) throw stale();
    const loginAttempt = pathname === "/api/v1/login" ? ++this.#loginAttempt : null;
    if (loginAttempt !== null) this.cancelLoginTransfer();
    try {
      const changing = this.#passwordChange;
      if (changing) await changing.catch(() => undefined);
      if (pathname === passwordPath && this.#work) await this.#work;
      await this.#credentials(epoch);
      this.#check(epoch);
      if (options.signal?.aborted) throw stale();
      let access = this.#access;
      let response = await this.#send(target, options, access);
      if (epoch !== this.#epoch || options.signal?.aborted) {
        await this.#discardLateSession(pathname, response);
        throw stale();
      }
      if (response.status === 401 && !mutations.has(pathname)) {
        // The server can revoke the old refresh token before the password
        // response reaches this device. Let its replacement finish first.
        const changing = this.#passwordChange;
        if (changing) await changing.catch(() => undefined);
        this.#check(epoch);
        if (this.#access === access) await this.#credentials(epoch, true);
        this.#check(epoch);
        access = this.#access;
        if (options.signal?.aborted) throw stale();
        response = await this.#send(target, options, access);
      }
      if (epoch !== this.#epoch || options.signal?.aborted) {
        await this.#discardLateSession(pathname, response);
        throw stale();
      }
      if (response.ok && mutations.has(pathname)) {
        const value = await response.clone().json();
        // Profile-first registration only acknowledges the request; it does
        // not create account credentials before mailbox proof.
        if (
          pathname === "/api/v1/register" &&
          response.status === 202 &&
          value.status === "accepted"
        )
          return response;
        const tokens = readTokens(value.native);
        const transfer = loginAttempt === null ? null : new AbortController();
        const cancelTransfer = () => transfer?.abort();
        const authorize = () => {
          this.#check(epoch);
          if (transfer?.signal.aborted || loginAttempt !== this.#loginAttempt) throw stale();
        };
        let installing = false;
        try {
          if (options.signal?.aborted) throw stale();
          if (transfer) {
            if (loginAttempt !== this.#loginAttempt) throw stale();
            this.#loginTransfer = transfer;
            options.signal?.addEventListener("abort", cancelTransfer, { once: true });
          }
          await this.options.beforeAccount?.(
            value.user ?? null,
            transfer ? {
              accessToken: tokens.accessToken,
              signal: transfer.signal,
              assertCurrent: authorize,
            } : undefined,
          );
          this.#check(epoch);
          if (transfer?.signal.aborted || options.signal?.aborted) throw stale();
          installing = true;
          await this.#accept(tokens, response, epoch, transfer ? authorize : undefined);
          if (transfer) authorize();
        } catch (error) {
          if (transfer && installing) await this.#discardInterruptedLogin(tokens);
          await this.#revoke(tokens.accessToken, tokens.refreshToken);
          throw error;
        } finally {
          options.signal?.removeEventListener("abort", cancelTransfer);
          if (this.#loginTransfer === transfer) this.#loginTransfer = null;
        }
        // The shared UI receives the public session, never the refresh secret.
        delete value.native;
        const headers = new Headers(response.headers);
        headers.delete("Content-Length");
        headers.delete("Content-Encoding");
        response = new Response(JSON.stringify(value), {
          status: response.status,
          statusText: response.statusText,
          headers,
        });
      }
      if (
        response.ok &&
        (pathname === "/api/v1/logout" ||
          pathname === "/api/v1/account/deletion")
      )
        await this.forget(false);
      return response;
    } catch (error) {
      if (error instanceof NativeResponse) {
        if (
          error.response.status === 401 &&
          pathname === "/api/v1/session" &&
          recoverSession
        )
          return this.#request(path, options, false);
        return error.response;
      }
      throw error;
    }
  }
  // Only the fixed native Apple billing operations use this callback. The
  // shared billing flow never sees the access or refresh token.
  async authorizeAppleBilling<T>(operation: (access: string) => Promise<T>): Promise<T> {
    if (this.options.platform !== "ios" || this.options.previewBilling !== true) throw stale();
    const epoch = this.#epoch;
    await this.#credentials(epoch);
    this.#check(epoch);
    if (!this.#access) throw stale();
    const result = await operation(this.#access);
    this.#check(epoch);
    return result;
  }
  get readNativeOffers(): NativeOfferReader | undefined {
    const purchase = this.options.purchaseNative;
    const readApple = this.options.readAppleOffers;
    const store = this.options.platform === "ios" ? "apple" : "play";
    if (!purchase || (store === "apple" && !readApple)) return undefined;
    return async (owner, signal) => {
      const epoch = this.#epoch;
      const revision = this.#accountRevision;
      const checkAccount = () => {
        this.#check(epoch);
        if (revision !== this.#accountRevision || this.#accountChanges) throw stale();
      };
      checkAccount();
      if (signal?.aborted || !/^[1-9][0-9]{0,19}$/.test(owner) || this.#purchaseInFlight) throw stale();
      await this.#credentials(epoch);
      const access = this.#access;
      const checkAccess = () => {
        checkAccount();
        if (!access || this.#access !== access || this.#deadline <= this.#now() ||
            this.#fault || this.#work) throw stale();
      };
      checkAccess();
      if (signal?.aborted || !access) throw stale();
      let value: unknown;
      let ticket: string | undefined;
      if (store === "apple" && readApple) {
        const response = await readApple(access, owner);
        checkAccess();
        if (signal?.aborted) throw stale();
        if (!response || typeof response !== "object" || Object.keys(response).length !== 1 ||
            !("terms" in response)) throw stale();
        if (response.terms === null) return null;
        value = response.terms;
        if (!value || typeof value !== "object" || !("owner" in value) || value.owner !== owner ||
            !("ticket" in value) || typeof value.ticket !== "string" ||
            !/^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$/.test(value.ticket)) throw stale();
        ticket = value.ticket;
      } else {
        const response = await this.#send("/api/native/v1/billing/play/offers", { signal }, access);
        checkAccess();
        if (signal?.aborted) throw stale();
        if (response.status === 404) return null;
        if (!response.ok || response.headers.get("X-MyChef-User") !== owner) throw stale();
        value = await response.json();
      }
      checkAccess();
      if (signal?.aborted || typeof value !== "object" || value === null ||
          !("currency" in value) || value.currency !== "EUR" ||
          !("offers" in value) || !Array.isArray(value.offers) ||
          value.offers.length !== 2 || !value.offers.every(isNativeStoreOffer) ||
          value.offers[0].interval !== "monthly" || value.offers[1].interval !== "annual") {
        throw new Error("Premium plans are unavailable.");
      }
      const offers = Object.freeze(value.offers.map(({ interval, priceMicros }) => Object.freeze({ interval, priceMicros })));
      let used = false;
      return {
        store,
        offers,
        purchase: async (offer) => {
          checkAccess();
          const chosen = offers.find((term) => term.interval === offer.interval && term.priceMicros === offer.priceMicros);
          if (!chosen || used || this.#purchaseInFlight) throw new Error("Open Premium again to check availability.");
          used = true;
          this.#purchaseInFlight = true;
          try {
            const outcome = await purchase(access, owner, chosen, ticket);
            checkAccess();
            return outcome;
          } finally {
            this.#purchaseInFlight = false;
          }
        },
      };
    };
  }

  request(path: string, options: RequestInit = {}) {
    const endpoint = path.split("?")[0];
    const accountChange = this.options.purchaseNative &&
      (mutations.has(endpoint) || endpoint === "/api/v1/logout" || endpoint === "/api/v1/account/deletion");
    if (accountChange) {
      this.#accountChanges++;
      this.#accountRevision++;
    }
    const response = this.#request(path, options, true);
    const request = accountChange ? response.finally(() => {
      this.#accountChanges--;
      this.#accountRevision++;
    }) : response;
    if (path.split("?")[0] !== passwordPath) return request;
    const changing = request.finally(() => {
      if (this.#passwordChange === changing) this.#passwordChange = null;
    });
    this.#passwordChange = changing;
    return changing;
  }
}
