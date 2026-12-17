import { expect, test } from "bun:test";
import { disableReminderDevice, enableReminderDevice, forgetReminderDevice, parseReminderReference, setReminderBridge, syncReminderDevice } from "./reminder-device";
import { setPlatformTransport } from "./platform";

test("device registration follows account opt-in and OS permission", async () => {
  const events: string[] = [];
  let allowed = false;
  let token: string | null = null;
  const local = new Map<string, string>();
  const originalStorage = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  Object.defineProperty(globalThis, "localStorage", { configurable: true,
    value: { getItem: (key: string) => local.get(key) ?? null } });
  setReminderBridge({
    reminderPermission: async ({ prompt }) => {
      events.push(prompt ? "prompt" : "sync");
      return { allowed };
    },
    reminderRegistration: async () => ({ allowed, token }),
    stopReminderRegistration: async () => {
      events.push("stop");
    },
    openReminderSettings: async () => undefined,
  });
  setPlatformTransport({ native: true, forget: async () => undefined,
    request: async (path, options) => {
      expect(path).toBe("/api/v1/planning-reminders/installation");
      events.push(options?.method ?? "GET");
      return new Response(null, { status: 204 });
    },
  });
  try {
    await syncReminderDevice();
    expect(events).toEqual([]);
    expect(await enableReminderDevice(true)).toBe(false);
    expect(events.splice(0)).toEqual(["prompt", "DELETE"]);
    allowed = true;
    expect(await enableReminderDevice(true)).toBe(true);
    expect(events.splice(0)).toEqual(["prompt"]);
    token = "a".repeat(64);
    await syncReminderDevice();
    await syncReminderDevice();
    token = "b".repeat(64);
    await syncReminderDevice();
    expect(events.splice(0)).toEqual(["PUT", "PUT"]);
    await disableReminderDevice();
    await syncReminderDevice();
    expect(events).toEqual(["stop", "DELETE"]);
  } finally {
    await forgetReminderDevice();
    setPlatformTransport(null);
    if (originalStorage) Object.defineProperty(globalThis, "localStorage", originalStorage);
    else Reflect.deleteProperty(globalThis, "localStorage");
  }
});

test("reminder taps accept opaque references only", () => {
  expect(parseReminderReference("a".repeat(32))).toBe("a".repeat(32));
  for (const wrong of [
    "2026-11-16",
    "https://mychef.dev/app/",
    "A".repeat(32),
    "a".repeat(33),
    undefined,
  ]) {
    expect(parseReminderReference(wrong)).toBeNull();
  }
});

test("protected registration sends an empty native action and retries only after failure or a new callback", async () => {
  const descriptor = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  Object.defineProperty(globalThis, "localStorage", {
    configurable: true, value: { getItem: () => null },
  });
  const calls: Array<Pick<RequestInit, "method" | "body">> = [];
  let generation: string | null = null;
  let status = 503;
  setReminderBridge({
    reminderPermission: async () => ({ allowed: true }),
    reminderRegistration: async () => ({ allowed: true, token: null, nativeGeneration: generation }),
    stopReminderRegistration: async () => undefined,
    openReminderSettings: async () => undefined,
  });
  setPlatformTransport({
    native: true, forget: async () => undefined,
    request: async (path, options) => {
      expect(path).toBe("/api/v1/planning-reminders/installation");
      calls.push({ method: options?.method, body: options?.body });
      return new Response(null, { status });
    },
  });
  try {
    expect(await enableReminderDevice(true)).toBe(true);
    expect(calls).toHaveLength(0);
    generation = "00000000-0000-4000-8000-000000000001";
    await expect(syncReminderDevice()).rejects.toThrow();
    status = 204;
    await syncReminderDevice();
    await syncReminderDevice();
    generation = "00000000-0000-4000-8000-000000000002";
    await syncReminderDevice();
    await disableReminderDevice();
    expect(calls).toEqual([
      { method: "PUT", body: undefined },
      { method: "PUT", body: undefined },
      { method: "PUT", body: undefined },
      { method: "DELETE", body: undefined },
    ]);
  } finally {
    await forgetReminderDevice();
    setReminderBridge(null);
    setPlatformTransport(null);
    if (descriptor) Object.defineProperty(globalThis, "localStorage", descriptor);
    else Reflect.deleteProperty(globalThis, "localStorage");
  }
});
