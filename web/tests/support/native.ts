import type { BrowserContext, APIRequestContext } from "@playwright/test";
import { readFile } from "node:fs/promises";
import { resolve, join } from "node:path";
import type { NativeShoppingSnapshot } from "../../src/native-shopping";
import type { RuntimeSnapshot } from "../../src/native-runtime";
import type { NativeMediaBridge } from "../../src/platform-media";
import { personalPhoto } from "./personal-photo";
// This models OS ports around the real bundle/native server. It is deliberately
// not evidence of an Android install, filesystem encryption or Keystore use.
export async function fakeNative(
  context: BrowserContext,
  server: APIRequestContext,
  options: { platform?: "ios" | "android"; identityLane?: "preview"|"app"|"public-app"; identityActive?: boolean;
    reviewerOnly?: boolean;
    initialLink?: string;
    ordinary?: (method: string, path: string, authenticated: boolean) => {status: number; body: unknown} } = {},
) {
  const platform = options.platform ?? "android";
 const identityLane=options.identityLane??"preview";
 let identityActive=options.identityActive??false;
  let openFailed = false;
  let policyReads = 0;
  const watches = new Set<() => void>();
  let stallPolicy = false;
  let refresh: string | null = null,
    value: NativeShoppingSnapshot | null = null;
  let generation = crypto.randomUUID(),
    network = true,
    failStorage = false,
    access = "";
  let photos: Awaited<ReturnType<NativeMediaBridge["pickPhotos"]>>["files"] = [
    { mimeType: "image/png", data: personalPhoto.toString("base64") },
  ];
  let pickerCalls = 0,
    saveAllowed = true,
    failSave = false,
    recipeSaves = 0,
    photoReads = 0,
    pageImports = 0;
  let exportResponse: Buffer | null = null;
  const exports: { filename: string; bytes: Buffer }[] = [],
    links: string[] = [];
  let runtime: RuntimeSnapshot = { active: true, online: true, back: false, link: options.initialLink };
  const bundle = resolve(import.meta.dirname, "../../dist/app");
  await context.route("**/app/**", async (route) => {
    const path =
      new URL(route.request().url()).pathname.slice("/app/".length) ||
      "index.html";
    if (path.includes("..")) return route.abort();
    const ext = path.split(".").at(-1)!;
    const type: Record<string, string> = {
      html: "text/html",
      js: "application/javascript",
      css: "text/css",
      png: "image/png",
      woff: "font/woff",
      woff2: "font/woff2",
    };
    try {
      await route.fulfill({
        body: await readFile(join(bundle, path)),
        contentType: type[ext] ?? "application/octet-stream",
      });
    } catch {
      await route.fulfill({ status: 404, body: "" });
    }
  });
  async function invoke(method: string, input: any) {
    if (method === "readRuntime") {
      const result = { ...runtime, online: network };
      runtime = {
        ...runtime,
        back: false,
        link: undefined,
        invalidLink: undefined,
      };
      return result;
    }
    if (method === "removeListener") return;
    if (method === "configuration")
      return {
        platform,
        identityLane,
        apiOrigin: identityLane === "public-app" ? "https://mychef.dev" : "https://fixture-node.tailtest.ts.net:8977",
      };
    if (identityLane === "public-app") {
      if (method === "invalidatePublicAppleCheckout" || method === "stopReminderRegistration") return;
      if (method === "reminderPermission") return { state: "denied" };
      if (method === "pilotShoppingUpdate" && input.step === "inspect") return { value: null };
      if (method === "writePublicRefresh" && input.expected && input.expected !== refresh)
        throw new Error("Stale modeled session");
      method = method.replace(/^(read|write|clear)Public(Refresh|Shopping)$/, "$1$2");
    }
    if (method === "readRefresh") return { value: refresh };
    if (method === "writeRefresh") {
      refresh = input.value;
      return;
    }
    if (method === "readShopping") return { value, generation };
    if (method === "clearShopping") {
      value = null;
      generation = crypto.randomUUID();
      return { generation };
    }
    if (method === "writeShopping") {
      if (failStorage || input.generation !== generation)
        throw new Error("Synthetic protected-store failure");
      value = structuredClone(input.value);
      return;
    }
    if (method === "cancelRequest" || method === "cancelMedia") return;
    if (method === "pickPhotos") {
      pickerCalls++;
      return { files: structuredClone(photos) };
    }
    if (method === "saveExport") {
      if (saveAllowed)
        exports.push({
          filename: input.filename,
          bytes: Buffer.from(input.data, "base64"),
        });
      return { saved: saveAllowed };
    }
    if (method === "openExternal") {
      if (openFailed) throw new Error("No default browser");
      links.push(input.url);
      return;
    }
    if (method === "publicImage")
      return { mimeType: "image/png", data: personalPhoto.toString("base64") };
    if (method !== "request" || !network)
      throw new Error("Synthetic native network offline");
    if (!input.path.startsWith("/api/native/v1/") || input.headers.cookie)
      throw new Error("Unsafe native request");
    // UI policy fixture only: actual package/ingress isolation is verified by
    // native compiler and HTTP tests, not by this browser model.
    if (identityLane === "public-app") {
      const prefix = "/api/native/v1/ordinary/";
      if (input.path === "/api/native/v1/identity-status") {
        if (input.headers.accept === "application/json; watch=2" && identityActive) {
          await new Promise<void>((resolve) => {
            const finish = () => {
              clearTimeout(timer);
              watches.delete(finish);
              resolve();
            };
            const timer = setTimeout(finish, 3000);
            watches.add(finish);
          });
        } else policyReads++;
        if (stallPolicy) await new Promise((resolve) => setTimeout(resolve, 8000));
      }
      const reply = input.path === "/api/native/v1/identity-status"
        ? options.reviewerOnly
          ? { status: 200, body: { active: false, mode: "reviewer", revision: 1 } }
          : {status: 200, body: {active: identityActive, mode: identityActive ? "open" : "closed", revision: identityActive ? 2 : 0}}
        : input.path.startsWith(prefix) && options.ordinary?.(
            input.method, input.path.slice(prefix.length).split("?")[0], !!input.headers.authorization);
      if (!reply) throw new Error("Unexpected public transport");
      return {status: reply.status, headers: {"content-type": "application/json"},
        body: Buffer.from(JSON.stringify(reply.body)).toString("base64")};
    }
    if(input.path==="/api/native/v1/identity-status")return {status:200,headers:{"content-type":"application/json"},body:Buffer.from(JSON.stringify({active:identityActive})).toString("base64")};
    if (input.headers.authorization) access = input.headers.authorization;
    const photoSave =
      input.path === "/api/native/v1/personal-recipes" &&
      input.method === "POST";
    if (photoSave) recipeSaves++;
    if (input.path === "/api/native/v1/recipe-imports/photos") pageImports++;
    if (/^\/api\/native\/v1\/personal-photos\/[a-f0-9]{32}$/.test(input.path))
      photoReads++;
    const response = await server.fetch(input.path, {
      method: input.method,
      headers: input.headers,
      data: input.body ? Buffer.from(input.body, "base64") : undefined,
      maxRedirects: 0,
    });
    const body = await response.body();
    if (input.path === "/api/native/v1/account/export" && response.ok())
      exportResponse = body;
    if (photoSave && failSave && response.ok()) {
      failSave = false;
      throw new Error("Synthetic uncertain save");
    }
    return {
      status: response.status(),
      headers: response.headers(),
      body: body.toString("base64"),
    };
  }
  await context.exposeBinding(
    "__mychefNative",
    async (_source, method: string, input: any) => ({
      ...((await invoke(method, input)) ?? {}),
      _callNonce: input._callNonce,
    }),
  );
  await context.addInitScript((platform) => {
    const win = window as any;
    win.CapacitorCustomPlatform = { name: platform };
    const methods = [
      "configuration",
      "readRuntime",
      "removeListener",
      "readPublicRefresh", "writePublicRefresh", "readPublicShopping", "writePublicShopping",
      "clearPublicShopping", "invalidatePublicAppleCheckout", "pilotShoppingUpdate",
      "reminderPermission", "stopReminderRegistration",
      "readRefresh",
      "writeRefresh",
      "readShopping",
      "writeShopping",
      "clearShopping",
      "request",
      "cancelRequest",
      "cancelMedia",
      "pickPhotos",
      "saveExport",
      "openExternal",
      "publicImage",
    ];
    win.Capacitor = {
      PluginHeaders: [
        {
          name: "MyChefNative",
          methods: [
            ...methods.map((name) => ({ name, rtype: "promise" })),
            { name: "addListener", rtype: "callback" },
          ],
        },
      ],
      nativeCallback: (
        _plugin: string,
        method: string,
        _input: unknown,
        callback: () => void,
      ) => {
        if (method === "addListener") {
          win.__mychefRuntimeWake = callback;
          return "fixture-runtime";
        }
      },
      nativePromise: (_plugin: string, method: string, input: unknown) =>
        win.__mychefNative(method, input),
    };
  }, platform);
  return {
    runtime: async (value: Partial<RuntimeSnapshot>) => {
      runtime = { ...runtime, ...value };
      for (const page of context.pages())
        await page.evaluate(() => (window as any).__mychefRuntimeWake?.({}));
    },
    policyReads: () => policyReads,
    watching: () => watches.size > 0,
    stallPolicy: (stall: boolean) => { stallPolicy = stall; },
    identityPolicy(active: boolean, notify = true) {
      identityActive = active;
      if (notify) for (const finish of watches) finish();
    },
    network: (enabled: boolean) => {
      network = enabled;
    },
    failStorage: (enabled: boolean) => {
      failStorage = enabled;
    },
    snapshot: () => value,
    access: () => access,
    refresh: () => refresh,
    photos: (value: typeof photos) => {
      photos = value;
    },
    pickerCalls: () => pickerCalls,
    failNextSave: () => {
      failSave = true;
    },
    recipeSaves: () => recipeSaves,
    photoReads: () => photoReads,
    pageImports: () => pageImports,
    saveAllowed: (value: boolean) => {
      saveAllowed = value;
    },
    exports: () => exports,
    exportResponse: () => exportResponse,
    failExternal: (next: boolean) => { openFailed = next; },
    links: () => links,
  };
}
