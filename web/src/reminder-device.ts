import { api, APIError } from "./api";
import {
  nativeIdentityVerified,
  nativeIdentityLane,
  nativeIdentitySettledEvent,
  publicNativeAdmission,
  refreshNativeIdentity,
} from "./native-app-identity";

export function parseReminderReference(value: unknown): string | null {
  return typeof value === "string" && /^[0-9a-f]{32}$/.test(value)
    ? value
    : null;
}

export type NativeReminderBridge = {
  reminderPermission(input: { prompt: boolean }): Promise<{ allowed: boolean }>;
  reminderRegistration(): Promise<{ token: string | null; allowed: boolean; nativeGeneration?: string | null }>;
  stopReminderRegistration(): Promise<unknown>;
  openReminderSettings(): Promise<unknown>;
};
let bridge: NativeReminderBridge | null = null;
let activated = false;
let epoch = 0;
let writes = Promise.resolve();
let lastRegistration = "";

export function setReminderBridge(value: NativeReminderBridge | null) {
  bridge = value;
}

export const hasReminderBridge = () => bridge !== null;
export const reminderDeviceActive = () => activated;
const deviceChanged = () => globalThis.window?.dispatchEvent(new Event("mychef-reminder-device"));

const installation = "/planning-reminders/installation";

function queueUpdate(fn: () => Promise<void>) {
  const result = writes.then(fn);
  writes = result.catch(() => undefined);
  return result;
}

export function forgetReminderDevice(currentBridge = bridge) {
  epoch++;
  activated = false;
  lastRegistration = "";
  return currentBridge?.stopReminderRegistration().catch(() => undefined);
}

export async function syncReminderDevice() {
  if (!bridge || !activated) return;
  const requestEpoch = epoch;
  const result = await bridge.reminderRegistration();
  if (requestEpoch !== epoch || !activated) return;
  const { allowed, token, nativeGeneration } = result;
  await queueUpdate(async () => {
    if (requestEpoch !== epoch || !activated) return;
    if (!allowed) {
      await api(installation, { method: "DELETE" });
      if (requestEpoch !== epoch) return;
      lastRegistration = "";
      activated = false;
      deviceChanged();
      return;
    }
    const managed = "nativeGeneration" in result;
    const value = managed ? nativeGeneration : token;
    const shape = managed ? /^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$/i : /^[A-Za-z0-9_:-]{32,512}$/;
    if (typeof value !== "string" || !shape.test(value) || value === lastRegistration) return;
    await api(installation, {
      method: "PUT",
      ...(managed ? {} : { body: JSON.stringify({ token, osAllowed: true }) }),
    });
    if (requestEpoch === epoch) {
      lastRegistration = value;
      deviceChanged();
    }
  });
}

export async function enableReminderDevice(prompt: boolean) {
  if (!bridge) return false;
  const current = ++epoch;
  const result = await bridge.reminderPermission({ prompt });
  if (current !== epoch) return false;
  activated = result.allowed;
  deviceChanged();
  if (activated) await syncReminderDevice();
  else
    await queueUpdate(async () => {
      if (epoch !== current) return;
      await api(installation, { method: "DELETE" });
      lastRegistration = "";
    });
  return result.allowed;
}

export async function disableReminderDevice() {
  const stopped = forgetReminderDevice();
  const current = epoch;
  await queueUpdate(async () => {
    if (current !== epoch) return;
    await api(installation, { method: "DELETE" });
  });
  deviceChanged();
  await stopped;
}

export async function showReminderOSSettings() {
  await bridge?.openReminderSettings();
}

let pending: { reference: string; expires: number } | null = null;
export function captureReminderOpen(value: unknown) {
  const reference = parseReminderReference(value);
  if (!reference) return;
  pending = { reference, expires: performance.now() + 300_000 };
  globalThis.window?.dispatchEvent(new Event("mychef-reminder-open"));
}
export function peekReminderOpen() {
  if (pending && pending.expires <= performance.now()) pending = null;
  return pending?.reference ?? null;
}
export function discardReminderOpen() {
  pending = null;
}
export function clearReminderOpen(reference: string) {
  if (pending?.reference === reference) pending = null;
}

export function listenForReminderOpen(showWeek: (target: string) => void, unavailable: () => void) {
  let disposed = false;
  let opening = false;
  let waitingReference = "";
  const open = () => {
    const reference = peekReminderOpen();
    if (!reference || opening) return;
    opening = true;
    const publicLane = nativeIdentityLane() === "public-app";
    let waitingForVerification = false;
    const route = async () => {
      if (publicLane) {
        if (waitingReference !== reference) await refreshNativeIdentity();
        if (disposed || peekReminderOpen() !== reference) return;
        if (!nativeIdentityVerified()) {
          waitingForVerification = true;
          waitingReference = reference;
          return;
        }
        waitingReference = "";
        if (publicNativeAdmission().mode !== "open") {
          clearReminderOpen(reference);
          return;
        }
      }
      const { week: target } = await api<{ week: string }>("/planning-reminders/open", {
        method: "POST",
        body: JSON.stringify({ reference }),
      });
      if (disposed || peekReminderOpen() !== reference) return;
      clearReminderOpen(reference);
      showWeek(target);
    };
    void route().catch((error: unknown) => {
      if (disposed || peekReminderOpen() !== reference) return;
      const retryable = error instanceof APIError &&
        (error.status === 0 || error.status === 408 || error.status === 429 || error.status >= 500);
      if (publicLane && (retryable || !nativeIdentityVerified())) {
        waitingForVerification = !retryable;
        waitingReference = reference;
        return;
      }
      clearReminderOpen(reference);
      unavailable();
    }).finally(() => {
      opening = false;
      const pending = peekReminderOpen();
      if (!disposed && pending && (pending !== reference || (waitingForVerification && nativeIdentityVerified()))) open();
    });
  };
  const recheck = () => {
    if (waitingReference) open();
  };
  window.addEventListener("mychef-reminder-open", open);
  window.addEventListener(nativeIdentitySettledEvent, recheck);
  open();
  return () => {
    disposed = true;
    window.removeEventListener("mychef-reminder-open", open);
    window.removeEventListener(nativeIdentitySettledEvent, recheck);
  };
}
