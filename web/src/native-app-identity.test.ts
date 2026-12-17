import { expect, test } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { Welcome } from "./Account";
import { NativeIdentityBoundary } from "./NativeIdentityBoundary";
import {
  appOpeningLink,
  createIdentityAuthorization,
  installNativeIdentity,
  openNativeAppBrowserFallback,
  openNativeAppPrivacyPolicy,
  openNativeSubscriptionManagement,
  readNativeSubscriptionStatus,
  restoreNativeSubscription,
  validAppOpeningLink,
} from "./native-app-identity";

test("the public opening link is exact and belongs only to the app lane", () => {
  expect(validAppOpeningLink(appOpeningLink, "app")).toBe(true);
  for (const lane of ["preview", "unknown", undefined])
    expect(validAppOpeningLink(appOpeningLink, lane)).toBe(false);
  for (const value of [
    appOpeningLink + "?x=1",
    appOpeningLink + "#x",
    appOpeningLink + "/",
    "https://user@mychef.dev/app/open",
    "http://mychef.dev/app/open",
    "https://mychef.dev:443/app/open",
    "https://mychef.dev/app/%6fpen",
    "https://mychef.dev/other/../app/open",
    "https://foreign.test/app/open",
  ])
    expect(validAppOpeningLink(value, "app")).toBe(false);
});

test("candidate authorization starts closed and never falls back to an old online result", async () => {
  let reply: unknown = { active: true };
  const seen: boolean[] = [];
  const authorization = createIdentityAuthorization(
    "app",
    async () => reply,
    (value) => seen.push(value),
  );
  expect(authorization.allowed()).toBe(false);
  expect(await authorization.refresh()).toBe(true);
  expect(authorization.allowed()).toBe(true);
  reply = { active: false };
  expect(await authorization.refresh()).toBe(false);
  reply = { active: true };
  expect(await authorization.refresh()).toBe(true);
  reply = null;
  expect(await authorization.refresh()).toBe(false);
  expect(seen).toEqual([true, false, true, false]);
});

test("an old status response cannot reopen the candidate after an offline cutoff", async () => {
  let resolve!: (value: unknown) => void;
  const authorization = createIdentityAuthorization(
    "app",
    () => new Promise((done) => (resolve = done)),
    () => {},
  );
  const pending = authorization.refresh();
  authorization.suspend();
  resolve({ active: true });
  await pending;
  expect(authorization.allowed()).toBe(false);
});

test("the public build uses the exact app link and a fresh policy check", async () => {
  expect(validAppOpeningLink(appOpeningLink, "public-app")).toBe(true);
  expect(validAppOpeningLink(`${appOpeningLink}?next=1`, "public-app")).toBe(false);
  let response: { active: boolean; mode?: string } = { active: true };
  const authorization = createIdentityAuthorization("public-app", async () => response, () => {}, true);
  expect(authorization.allowed()).toBe(false);
  expect(await authorization.refresh()).toBe(false);
  response = { active: false, mode: "reviewer" };
  expect(await authorization.refresh()).toBe(true);
  authorization.suspend();
  expect(authorization.allowed()).toBe(false);
  response = { active: false };
  expect(await authorization.refresh()).toBe(false);
  const unsupported = createIdentityAuthorization("public-app", async () => ({ active: false, mode: "reviewer" }), () => {});
  expect(await unsupported.refresh()).toBe(false);
});

test("the paused public app opens its pinned browser fallback and privacy policy without a media or storage port", async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: new EventTarget() });
  const destinations: string[] = [];
  const bridge = {
    async request() {
      return { status: 200, headers: {}, body: btoa('{"active":false}') };
    },
    async cancelRequest() {},
    async openExternal({ url }: { url: string }) { destinations.push(url); },
  };
  try {
    await installNativeIdentity(bridge, "public-app");
    await openNativeAppBrowserFallback();
    await openNativeAppPrivacyPolicy();
    expect(destinations).toEqual(["https://mychef.dev/app/", "https://mychef.dev/privacy/app/"]);
    await installNativeIdentity(bridge, "preview");
    await expect(openNativeAppPrivacyPolicy()).rejects.toThrow();
  } finally {
    await installNativeIdentity(bridge, "preview");
    if (previousWindow) Object.defineProperty(globalThis, "window", previousWindow);
    else Reflect.deleteProperty(globalThis, "window");
  }
});

test("Preview needs no candidate status and keeps its offline behavior", async () => {
  let reads = 0;
  const authorization = createIdentityAuthorization(
    "preview",
    async () => {
      reads++;
      throw new Error();
    },
    () => {},
  );
  expect(authorization.allowed()).toBe(true);
  expect(await authorization.refresh()).toBe(true);
  authorization.suspend();
  expect(authorization.allowed()).toBe(true);
  expect(reads).toBe(0);
});

test("paused public builds can open store subscription management during a MyChef outage", async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: new EventTarget() });
  const destinations: string[] = [];
  let requests = 0;
  const bridge = {
    async request(): Promise<never> { requests++; throw new Error("offline"); },
    async cancelRequest() {},
    async openExternal({ url }: { url: string }) { destinations.push(url); },
  };
  try {
    for (const [platform, expectedURL] of [
      ["ios", "https://apps.apple.com/account/subscriptions"],
      ["android", "https://play.google.com/store/account/subscriptions"],
    ] as const) {
      await installNativeIdentity(bridge, "public-app", true, platform);
      const paused = renderToStaticMarkup(createElement(NativeIdentityBoundary, { children: "ordinary content" }));
      expect(paused).toContain("Manage subscription");
      expect(paused).toContain("MyChef must be available to check your subscription status or restore a purchase.");
      expect(paused).not.toContain("ordinary content");
      expect(paused).not.toContain("Checkout");
      const before = requests;
      await openNativeSubscriptionManagement();
      expect(destinations.at(-1)).toBe(expectedURL);
      expect(requests).toBe(before);
    }
    for (const lane of ["app", "preview"] as const) {
      await installNativeIdentity(bridge, lane, false, "ios");
      const page = renderToStaticMarkup(createElement(NativeIdentityBoundary, { children: "private content" }));
      expect(page).not.toContain("Manage subscription");
      await expect(openNativeSubscriptionManagement()).rejects.toThrow();
    }
    expect(destinations).toHaveLength(2);
  } finally {
    await installNativeIdentity(bridge, "preview");
    if (previousWindow) Object.defineProperty(globalThis, "window", previousWindow);
    else Reflect.deleteProperty(globalThis, "window");
  }
});

test("paused subscriber status uses public credentials once without a session or store reference", async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: new EventTarget() });
  const calls: { path: string; method: string; headers: Record<string, string>; body?: string }[] = [];
  const bridge = {
    async request(input: typeof calls[number]) {
      calls.push(input);
      return input.path.endsWith("identity-status")
        ? { status: 200, headers: {}, body: btoa('{"active":false,"mode":"closed"}') }
        : { status: 200, headers: {}, body: btoa('{"pending":true,"management":{"store":"apple","state":"pending_verification"}}') };
    },
    async cancelRequest() {},
    async openExternal() {},
  };
  try {
    await installNativeIdentity(bridge, "public-app", true, "ios");
    const paused = renderToStaticMarkup(createElement(NativeIdentityBoundary, { children: "ordinary content" }));
    expect(paused).toContain("Check subscription status");
    expect(paused).not.toContain("ordinary content");
    const email = "member@example.test", password = "synthetic-test&amp;123";
    await expect(readNativeSubscriptionStatus(email, password)).resolves.toEqual({ state: "pending" });
    const command = calls.at(-1)!;
    expect(command.path).toBe("/api/native/v1/subscription/status");
    expect(command.method).toBe("POST");
    expect(command.headers).toEqual({ accept: "application/json", "content-type": "application/json" });
    expect(JSON.parse(atob(command.body!))).toEqual({ email, password });
    await installNativeIdentity(bridge, "app", false, "android");
    const priorCalls = calls.length;
    await expect(readNativeSubscriptionStatus(email, password)).rejects.toThrow();
    expect(calls).toHaveLength(priorCalls);
  } finally {
    await installNativeIdentity(bridge, "preview");
    if (previousWindow) Object.defineProperty(globalThis, "window", previousWindow);
    else Reflect.deleteProperty(globalThis, "window");
  }
});

test.each([["ios", "App Store"], ["android", "Google Play"]] as const)(
  "paused %s restore calls only the native store bridge with the supplied MyChef credentials", async (platform, store) => {
  const previousWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: new EventTarget() });
  const restoreCalls: { email: string; password: string }[] = [];
  const apiPaths: string[] = [];
  let answer: unknown = { restored: true };
  const bridge = {
    async request({ path }: { path: string }) {
      apiPaths.push(path);
      return { status: 200, headers: {}, body: btoa('{"active":false,"mode":"closed"}') };
    },
    async cancelRequest() {},
    async openExternal() {},
    async restorePublicSubscription(input: { email: string; password: string }) {
      restoreCalls.push(input);
      return answer;
    },
  };
  try {
    await installNativeIdentity(bridge, "public-app", true, platform);
    const form = renderToStaticMarkup(createElement(NativeIdentityBoundary, { children: "ordinary content" }));
    expect(form).toContain(`Restore ${store} purchase`);
    expect(form).not.toContain("ordinary content");
    const email = "member@example.test", password = "synthetic-sign-in-1";
    await expect(restoreNativeSubscription(email, password)).resolves.toBe(true);
    expect(restoreCalls).toEqual([{ email, password }]);
    expect(apiPaths).toEqual(["/api/native/v1/identity-status"]);
    answer = { restored: true, receipt: "unexpected" };
    await expect(restoreNativeSubscription(email, password)).rejects.toThrow();
    for (const lane of ["app", "preview"] as const) {
      const before = restoreCalls.length;
      await installNativeIdentity(bridge, lane, false, platform);
      expect(renderToStaticMarkup(createElement(NativeIdentityBoundary, { children: "private app" })))
        .not.toContain(`Restore ${store} purchase`);
      await expect(restoreNativeSubscription(email, password)).rejects.toThrow();
      expect(restoreCalls).toHaveLength(before);
    }
  } finally {
    await installNativeIdentity(bridge, "preview");
    if (previousWindow) Object.defineProperty(globalThis, "window", previousWindow);
    else Reflect.deleteProperty(globalThis, "window");
  }
});

test("the public reviewer form offers only sign-in and the privacy policy", async () => {
  const previousWindow = Object.getOwnPropertyDescriptor(globalThis, "window");
  Object.defineProperty(globalThis, "window", { configurable: true, value: new EventTarget() });
  const bridge = {
    async request() { return { status: 200, headers: {}, body: btoa('{"active":false,"mode":"reviewer"}') }; },
    async cancelRequest() {},
    async openExternal() {},
  };
  const welcome = () => renderToStaticMarkup(createElement(Welcome, {
    onSession() {},
    onForgotPassword() {},
  }));
  try {
    await installNativeIdentity(bridge, "public-app", true);
    expect(welcome()).toContain("Sign in to MyChef");
    expect(welcome()).toContain("Privacy Policy");
    expect(welcome()).not.toContain("Sign up");
    expect(welcome()).not.toContain("Forgot password?");
    await installNativeIdentity(bridge, "preview");
    expect(welcome()).toContain("Sign up");
    expect(welcome()).toContain("Forgot password?");
  } finally {
    await installNativeIdentity(bridge, "preview");
    if (previousWindow) Object.defineProperty(globalThis, "window", previousWindow);
    else Reflect.deleteProperty(globalThis, "window");
  }
});

test("ordinary public access needs an explicit revision and does not restore stale mode", async () => {
  let response: unknown = { active: true, mode: "open" };
  const notices: boolean[] = [];
  const auth = createIdentityAuthorization("public-app", async () => response, (allowed) => notices.push(allowed), true);
  expect(await auth.refresh()).toBe(false);
  response = { active: true, mode: "open", revision: 3 };
  expect(await auth.refresh()).toBe(true);
  const first = auth.publicAdmission();
  expect(await auth.refresh()).toBe(true);
  expect(auth.publicAdmission()).toBe(first);
  response = { active: true, mode: "open", revision: 4 };
  expect(await auth.refresh()).toBe(true);
  expect(auth.publicAdmission()).not.toBe(first);
  response = { active: false, mode: "reviewer" };
  expect(await auth.refresh()).toBe(true);
  expect(auth.publicAdmission().mode).toBe("reviewer");
  auth.suspend();
  expect(auth.publicAdmission().mode).toBe("closed");
  expect(notices).toEqual([true, true, true, false]);
});
