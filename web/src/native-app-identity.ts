import { decodeNativeBytes, encodeNativeBytes } from "./native-bytes";
import { secureUUID } from "./secure-uuid";
import type { NativeBridge } from "./native-platform";
import type { NativeMediaBridge } from "./platform-media";

export type NativeIdentityLane = "preview" | "app" | "public-app";

function isNativeIdentityLane(lane: unknown): lane is NativeIdentityLane {
  return lane === "preview" || lane === "app" || lane === "public-app";
}

export const appOpeningLink = "https://mychef.dev/app/open";
export const appBrowserFallback = "https://mychef.dev/app/";
export const appPrivacyPolicy = "https://mychef.dev/privacy/app/";
export const publicAccountPages = {
  signup: "https://mychef.dev/app/?view=signup",
  recovery: "https://mychef.dev/app/?view=forgot-password",
  support: "https://mychef.dev/support/",
} as const;
export type PublicAccountPage = keyof typeof publicAccountPages;
let openAccountPage: ((page: PublicAccountPage) => Promise<void>) | undefined;

export async function openPublicAccountPage(page: PublicAccountPage): Promise<void> {
  if (!openAccountPage || publicNativeAdmission().mode !== "open" ||
      !Object.hasOwn(publicAccountPages, page)) throw new Error("Account link unavailable.");
  await openAccountPage(page);
}

const subscriptionManagementURLs = {
  ios: "https://apps.apple.com/account/subscriptions",
  android: "https://play.google.com/store/account/subscriptions",
} as const;
let openBrowserFallback: (() => Promise<void>) | undefined;
let openPrivacyPolicy: (() => Promise<void>) | undefined;
let openSubscriptionManagement: (() => Promise<void>) | undefined;

export type NativeSubscriberStatus =
  | { state: "active"; paidThrough: number }
  | { state: "pending" | "ended" | "revoked" | "unavailable" };
let loadSubscriberStatus: ((email: string, password: string) => Promise<NativeSubscriberStatus>) | undefined;
type NativeSubscriberRestoreBridge = {
  restorePublicSubscription(input: { email: string; password: string }): Promise<unknown>;
};
let restoreSubscriber: ((email: string, password: string) => Promise<boolean>) | undefined;

export async function openNativeAppBrowserFallback(): Promise<void> {
  if (!openBrowserFallback) throw new Error("The browser fallback is unavailable.");
  await openBrowserFallback();
}
export async function openNativeAppPrivacyPolicy(): Promise<void> {
  if (!openPrivacyPolicy) throw new Error("The privacy link is unavailable.");
  await openPrivacyPolicy();
}
export async function openNativeSubscriptionManagement(): Promise<void> {
  if (!openSubscriptionManagement) throw new Error("Subscription management is unavailable.");
  await openSubscriptionManagement();
}

export async function readNativeSubscriptionStatus(email: string, password: string): Promise<NativeSubscriberStatus> {
  if (!loadSubscriberStatus) throw new Error("Subscription status is unavailable.");
  return loadSubscriberStatus(email, password);
}

let subscriberRestoreStore: string | undefined;
export const nativeSubscriptionRestoreStore = () => subscriberRestoreStore;

export async function restoreNativeSubscription(email: string, password: string): Promise<boolean> {
  if (!restoreSubscriber) throw new Error("Subscription restore is unavailable.");
  return restoreSubscriber(email, password);
}

function parseSubscriberStatus(value: unknown): NativeSubscriberStatus {
  if (typeof value !== "object" || !value || !("pending" in value) || typeof value.pending !== "boolean")
    throw new Error("Subscription status is unavailable.");
  if ("subscription" in value) {
    const subscription = value.subscription;
    if (typeof subscription !== "object" || !subscription || !("paidThrough" in subscription) ||
        typeof subscription.paidThrough !== "string") throw new Error("Subscription status is unavailable.");
    const paidThrough = Date.parse(subscription.paidThrough);
    if (!Number.isFinite(paidThrough)) throw new Error("Subscription status is unavailable.");
    return { state: "active", paidThrough };
  }
  if ("management" in value) {
    const management = value.management;
    if (typeof management !== "object" || !management || !("state" in management))
      throw new Error("Subscription status is unavailable.");
    if (management.state === "ended" || management.state === "revoked") return { state: management.state };
    if (management.state === "pending_verification") return { state: "pending" };
    throw new Error("Subscription status is unavailable.");
  }
  return { state: value.pending ? "pending" : "unavailable" };
}

export function validAppOpeningLink(value: unknown, lane: unknown) {
  return (lane === "app" || lane === "public-app") && value === appOpeningLink;
}

export type PublicNativeAdmission = Readonly<{
  mode: "closed" | "reviewer" | "open";
  revision?: number;
}>;
const closedAdmission: PublicNativeAdmission = { mode: "closed" };

export function createIdentityAuthorization(
  lane: unknown,
  read: () => Promise<unknown>,
  publish: (active: boolean) => void,
  reviewerClient = false,
  settled: () => void = () => {},
) {
  if (!isNativeIdentityLane(lane))
    throw new Error("Unsupported native identity.");
  let allowed = lane === "preview",
    generation = 0,
    admission = closedAdmission,
    checking = false,
    definitive = false;
  const update = (next: boolean, mode = closedAdmission) => {
    const changed = admission.mode !== mode.mode || admission.revision !== mode.revision;
    if (changed) admission = mode;
    if (allowed !== next || changed) {
      allowed = next;
      publish(next);
    }
  };
  return {
    allowed: () => allowed,
    publicAdmission: () => admission,
    checking: () => checking,
    definitive: () => definitive,
    withdraw(known: boolean) {
      if (admission.mode !== "open") return;
      generation++;
      checking = false;
      definitive = known;
      update(false);
      settled();
    },
    suspend() {
      if (lane !== "preview") {
        generation++;
        checking = true;
        definitive = false;
        update(false);
      }
    },
    async refresh() {
      if (lane === "preview") return true;
      const current = ++generation;
      checking = true;
      let next = false;
      let mode = closedAdmission;
      let known = false;
      try {
        const value = await read();
        if (typeof value === "object" && value !== null && "active" in value) {
          if (lane !== "public-app") {
            next = value.active === true;
          } else if (reviewerClient && "mode" in value) {
            if (value.active === false && value.mode === "reviewer") {
              const revision = "revision" in value && typeof value.revision === "number" &&
                Number.isSafeInteger(value.revision) && value.revision > 0 ? value.revision : undefined;
              mode = { mode: "reviewer", revision };
            } else if (value.active === true && value.mode === "open" &&
                       "revision" in value && typeof value.revision === "number" &&
                       Number.isSafeInteger(value.revision) && value.revision > 0) {
              mode = { mode: "open", revision: value.revision };
            }
            next = mode.mode !== "closed";
            known = next || (value.active === false && value.mode === "closed");
          }
        }
      } catch {
        /* An unavailable server grants no candidate authority. */
      }
      if (current === generation) {
        checking = false;
        definitive = known;
        update(next, mode);
        settled();
      }
      return current === generation && allowed;
    },
  };
}

export const nativeIdentityEvent = "mychef-native-identity-policy";
export const nativeIdentitySettledEvent = "mychef-native-identity-settled";
export const nativeLinkFailureEvent = "mychef-native-app-link-failure";
let linkFailure = false;
export const nativeLinkFailed = () => linkFailure;
export function reportNativeLinkFailure() {
  if (identityLane !== "preview") {
    linkFailure = true;
    window.dispatchEvent(new Event(nativeLinkFailureEvent));
  }
}
export function clearNativeLinkFailure() {
  linkFailure = false;
  window.dispatchEvent(new Event(nativeLinkFailureEvent));
}
let identityLane: NativeIdentityLane = "preview";
let authorization = createIdentityAuthorization(
  "preview",
  async () => null,
  () => {},
);
export let observeNativeAdmission: () => (() => void) | undefined = () => undefined;
export const nativeIdentityAllowed = () => authorization.allowed();
export const nativeIdentityLane = () => identityLane;
export const publicNativeAdmission = () => authorization.publicAdmission();
export const nativeIdentityChecking = () => authorization.checking();
export const nativeIdentityVerified = () => !authorization.checking() && authorization.definitive();
export const refreshNativeIdentity = () => authorization.refresh();
export const suspendNativeIdentity = () => authorization.suspend();

export async function installNativeIdentity(
  bridge: Pick<NativeBridge, "request" | "cancelRequest"> & Pick<NativeMediaBridge, "openExternal"> & Partial<NativeSubscriberRestoreBridge>,
  lane: unknown,
  reviewerClient = false,
  platform?: keyof typeof subscriptionManagementURLs,
) {
  if (!isNativeIdentityLane(lane))
    throw new Error("Unsupported native identity.");
  identityLane = lane;
  openBrowserFallback = lane === "preview" ? undefined : () => bridge.openExternal({ url: appBrowserFallback });
  openAccountPage = lane === "public-app"
    ? (page) => bridge.openExternal({ url: publicAccountPages[page] })
    : undefined;
  openPrivacyPolicy = lane === "public-app" ? () => bridge.openExternal({ url: appPrivacyPolicy }) : undefined;
  openSubscriptionManagement = lane === "public-app" && platform
    ? () => bridge.openExternal({ url: subscriptionManagementURLs[platform] })
    : undefined;
  loadSubscriberStatus = lane === "public-app" && platform ? async (email, password) => {
    const payload = new TextEncoder().encode(JSON.stringify({ email, password }));
    if (!email.trim() || !password || payload.byteLength > 4096) throw new Error("Check your sign-in details.");
    const answer = await bridge.request({
      requestId: secureUUID(),
      path: "/api/native/v1/subscription/status",
      method: "POST",
      headers: { accept: "application/json", "content-type": "application/json" },
      body: encodeNativeBytes(payload),
    });
    if (answer.status === 404) return { state: "unavailable" };
    if (answer.status !== 200 || answer.body.length > 5464) throw new Error("Subscription status is unavailable.");
    return parseSubscriberStatus(JSON.parse(new TextDecoder().decode(decodeNativeBytes(answer.body, 4096))));
  } : undefined;
  const nativeRestore = bridge.restorePublicSubscription;
  subscriberRestoreStore = lane === "public-app" && platform && nativeRestore
    ? platform === "ios" ? "App Store" : "Google Play"
    : undefined;
  restoreSubscriber = subscriberRestoreStore && nativeRestore ? async (email, password) => {
    const result = await nativeRestore({ email, password });
    if (!result || typeof result !== "object" || Object.keys(result).length !== 1 ||
        !("restored" in result) || typeof result.restored !== "boolean")
      throw new Error("Subscription restore is unavailable.");
    return result.restored;
  } : undefined;
  const readPolicy = async (revision?: number, signal?: AbortSignal) => {
    const requestId = secureUUID();
    let timeout: ReturnType<typeof setTimeout> | undefined;
    const cancel = () => void bridge.cancelRequest({ requestId }).catch(() => undefined);
    signal?.addEventListener("abort", cancel, { once: true });
    const expired = new Promise<never>((_, reject) => {
      timeout = setTimeout(() => {
        cancel();
        reject(new Error("Candidate policy unavailable."));
      }, 5000);
    });
    try {
      const result = await Promise.race([
        bridge.request({
          requestId,
          path: "/api/native/v1/identity-status",
          method: "GET",
          headers: { accept: revision ? `application/json; watch=${revision}` : "application/json" },
        }),
        expired,
      ]);
      if (result.status !== 200 || result.body.length > 4096)
        throw new Error("Candidate policy unavailable.");
      return JSON.parse(
        new TextDecoder().decode(decodeNativeBytes(result.body, 2048)),
      );
    } finally {
      signal?.removeEventListener("abort", cancel);
      clearTimeout(timeout);
    }
  };

  // The mounted boundary owns exactly one watch for its current admission.
  // A watch can withdraw access but can never grant it to a new login.
  observeNativeAdmission = () => {
    const current = authorization.publicAdmission();
    if (current.mode !== "open") return;
    const controller = new AbortController();
    const live = () => !controller.signal.aborted && authorization.publicAdmission() === current;
    const observe = async () => {
      while (live()) {
        const start = Date.now();
        let value;
        try {
          value = await readPolicy(current.revision, controller.signal);
        } catch {
          if (live()) authorization.withdraw(false);
          return;
        }
        if (!live()) return;
        if (value?.active !== true || value.mode !== "open" || value.revision !== current.revision) {
          authorization.withdraw(value?.active === false && value.mode === "closed" ||
            value?.active === true && value.mode === "open" && Number.isSafeInteger(value.revision));
          return;
        }
        // An older origin may answer immediately. Avoid a tight request loop.
        const delay = 1000 - (Date.now() - start);
        if (delay > 0) await new Promise((resolve) => setTimeout(resolve, delay));
      }
    };
    void observe();
    return () => controller.abort();
  };
  authorization = createIdentityAuthorization(
    lane,
    readPolicy,
    () => window.dispatchEvent(new Event(nativeIdentityEvent)),
    reviewerClient,
    () => window.dispatchEvent(new Event(nativeIdentitySettledEvent)),
  );
  if (lane === "preview") return;
  window.addEventListener("offline", () => authorization.suspend());
  window.addEventListener("online", () => {authorization.suspend();void authorization.refresh();});
  window.addEventListener(
    "mychef-native-resume",
    () => void authorization.refresh(),
  );
  await authorization.refresh();
}
