import { decodeNativeBytes } from "./native-bytes";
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
let openBrowserFallback: (() => Promise<void>) | undefined;
let openPrivacyPolicy: (() => Promise<void>) | undefined;

export async function openNativeAppBrowserFallback(): Promise<void> {
  if (!openBrowserFallback) throw new Error("The browser fallback is unavailable.");
  await openBrowserFallback();
}
export async function openNativeAppPrivacyPolicy(): Promise<void> {
  if (!openPrivacyPolicy) throw new Error("The privacy link is unavailable.");
  await openPrivacyPolicy();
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
export const nativeIdentityAllowed = () => authorization.allowed();
export const nativeIdentityLane = () => identityLane;
export const publicNativeAdmission = () => authorization.publicAdmission();
export const nativeIdentityVerified = () => !authorization.checking() && authorization.definitive();
export const refreshNativeIdentity = () => authorization.refresh();
export const suspendNativeIdentity = () => authorization.suspend();

export async function installNativeIdentity(
  bridge: Pick<NativeBridge, "request" | "cancelRequest"> & Pick<NativeMediaBridge, "openExternal">,
  lane: unknown,
  reviewerClient = false,
) {
  if (!isNativeIdentityLane(lane))
    throw new Error("Unsupported native identity.");
  identityLane = lane;
  openBrowserFallback = lane === "preview" ? undefined : () => bridge.openExternal({ url: appBrowserFallback });
  openPrivacyPolicy = lane === "public-app" ? () => bridge.openExternal({ url: appPrivacyPolicy }) : undefined;
  authorization = createIdentityAuthorization(
    lane,
    async () => {
      const requestId = secureUUID();
      let timeout: ReturnType<typeof setTimeout> | undefined;
      const expired = new Promise<never>((_, reject) => {
        timeout = setTimeout(() => {
          void bridge.cancelRequest({ requestId }).catch(() => undefined);
          reject(new Error("Candidate policy unavailable."));
        }, 5000);
      });
      try {
        const result = await Promise.race([
          bridge.request({
            requestId,
            path: "/api/native/v1/identity-status",
            method: "GET",
            headers: { accept: "application/json" },
          }),
          expired,
        ]);
        if (result.status !== 200 || result.body.length > 4096)
          throw new Error("Candidate policy unavailable.");
        return JSON.parse(
          new TextDecoder().decode(decodeNativeBytes(result.body, 2048)),
        );
      } finally {
        clearTimeout(timeout);
      }
    },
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
