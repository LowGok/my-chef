import { expect, spyOn, test } from "bun:test";
import { isolateNativeBridge } from "./native-bridge";

test("native replies must echo the unique call nonce before private values are accepted", async () => {
  const seen: string[] = [];
  const raw = {
    async readRefresh(input: Record<string, unknown>) {
      seen.push(input._callNonce as string);
      return { _callNonce: input._callNonce, value: "a".repeat(64) };
    },
  };
  const bridge = isolateNativeBridge<{
    readRefresh(): Promise<{ value: string }>;
  }>(raw);
  expect(await bridge.readRefresh()).toEqual({ value: "a".repeat(64) });
  await bridge.readRefresh();
  expect(seen[0]).toMatch(/^[a-f0-9-]{36}$/);
  expect(seen[0]).not.toBe(seen[1]);
});

test("the native bridge still produces unique secure v4 nonces on iOS 15.0 to 15.3", async () => {
  const unavailable = spyOn(crypto, "randomUUID").mockImplementation(() => { throw new Error("Unavailable on early iOS 15"); });
  try {
    const observed: unknown[] = [];
    const bridge = isolateNativeBridge<{ configuration(): Promise<unknown> }>({
      async configuration(input) {
        observed.push(input._callNonce);
        return { _callNonce: input._callNonce };
      },
    });
    await bridge.configuration();
    await bridge.configuration();
    for (const nonce of observed) {
      expect(nonce).toMatch(/^[a-f0-9]{8}-[a-f0-9]{4}-4[a-f0-9]{3}-[89ab][a-f0-9]{3}-[a-f0-9]{12}$/);
    }
    expect(new Set(observed).size).toBe(2);
  } finally {
    unavailable.mockRestore();
  }
});

test("a callback collision with an older view fails without exposing the old payload or OS error", async () => {
  const raw = {
    async readRefresh() {
      return { _callNonce: "old-view", value: "PRIVATE_PREVIOUS_VIEW" };
    },
  };
  const bridge = isolateNativeBridge<{ readRefresh(): Promise<unknown> }>(raw);
  await expect(bridge.readRefresh()).rejects.toThrow(
    "The native app response could not be verified.",
  );
  raw.readRefresh = async () => {
    throw new Error("PRIVATE_OS_ERROR");
  };
  await expect(bridge.readRefresh()).rejects.toThrow(
    "The native app response could not be verified.",
  );
});
