import { expect, test } from "bun:test";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { Welcome } from "./Account";
import {
  appOpeningLink,
  createIdentityAuthorization,
  installNativeIdentity,
  openNativeAppBrowserFallback,
  openNativeAppPrivacyPolicy,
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
