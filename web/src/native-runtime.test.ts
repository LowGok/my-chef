import { expect, test } from "bun:test";
import {
  createNativeRuntime,
  validateNativeProof,
  type RuntimeSnapshot,
} from "./native-runtime";
const origin = "https://fixture-node.tailtest.ts.net:8977";
const proof = "a".repeat(43);
test("app-opening handoff is exact, one-shot and separate from private proof",async()=>{
 const events:unknown[]=[];
 let link:string|undefined="https://mychef.dev/app/open";
 const runtime=createNativeRuntime({async readRuntime(){const current=link;link=undefined;return {active:true,online:true,back:false,link:current};}},origin,event=>events.push(event),"app");
 await runtime.wake();await runtime.wake();
 expect(events).toEqual([{type:"connection",active:true,online:true},{type:"app-open"}]);
 link=`${origin}/app/reset-password#${proof}`;await runtime.wake();
 expect(events.at(-1)).toEqual({type:"proof",entry:{kind:"reset-password",proof}});
});
test("account links accept only exact private HTTPS proof routes without stored navigation", () => {
  for (const kind of [
    "signup",
    "verify-email",
    "change-email",
    "reset-password",
  ] as const)
    expect(
      validateNativeProof(`${origin}/app/${kind}#${proof}`, origin),
    ).toEqual({ kind, proof });
  for (const url of [
    `https://foreign.test/app/signup#${proof}`,
    `${origin}/app/signup?token=x#${proof}`,
    `${origin}/app/%73ignup#${proof}`,
    `${origin}/app/signup#short`,
    `${origin}/app/recipe#${proof}`,
    `https://user:pass@fixture-node.tailtest.ts.net:8977/app/signup#${proof}`,
  ])
    expect(validateNativeProof(url, origin)).toBeNull();
});
test("runtime wakeups reveal no payload and pull links once through a verified bridge", async () => {
  let snapshot: RuntimeSnapshot = {
    active: true,
    online: true,
    back: false,
    link: `${origin}/app/reset-password#${proof}`,
  };
  const events: unknown[] = [];
  const runtime = createNativeRuntime(
    {
      async readRuntime() {
        const result = snapshot;
        snapshot = { active: true, online: true, back: false };
        return result;
      },
    },
    origin,
    (event) => events.push(event),
  );
  await runtime.wake();
  expect(events).toEqual([
    { type: "connection", active: true, online: true },
    { type: "proof", entry: { kind: "reset-password", proof } },
  ]);
  await runtime.wake();
  expect(events).toHaveLength(2);
  snapshot = { active: false, online: false, back: false };
  await runtime.wake();
  snapshot = {
    active: true,
    online: true,
    back: true,
    link: `${origin}/app/signup#short`,
  };
  await runtime.wake();
  expect(events.slice(-3)).toEqual([
    { type: "connection", active: true, online: true },
    { type: "invalid-link" },
    { type: "back" },
  ]);
});
test("runtime sanitizes bridge failures and suppresses replies after shutdown", async () => {
  let done!: (value: RuntimeSnapshot) => void;
  const events: unknown[] = [];
  const runtime = createNativeRuntime(
    { readRuntime: () => new Promise((resolve) => (done = resolve)) },
    origin,
    (event) => events.push(event),
  );
  const wake = runtime.wake();
  runtime.stop();
  done({
    active: true,
    online: true,
    back: true,
    link: `${origin}/app/signup#${proof}`,
  });
  await wake;
  expect(events).toEqual([]);
  const broken = createNativeRuntime(
    {
      async readRuntime() {
        throw new Error("private canary");
      },
    },
    origin,
    (event) => events.push(event),
  );
  await broken.wake();
  expect(events).toEqual([{ type: "unavailable" }]);
});

test("native text size follows legitimate changes without forwarding invalid preferences", async () => {
  let textScale: number | undefined = 1;
  const events: unknown[] = [];
  const runtime = createNativeRuntime(
    {
      async readRuntime() {
        return { active: true, online: true, back: false, textScale };
      },
    },
    origin,
    (event) => events.push(event),
  );
  for (const value of [1, 1.529, 1.529, NaN, 400, undefined, 1]) {
    textScale = value;
    await runtime.wake();
  }
  expect(events).toEqual([
    { type: "connection", active: true, online: true },
    { type: "text-size", percent: 100 },
    { type: "text-size", percent: 153 },
    { type: "text-size", percent: 100 },
  ]);
});

test("the public build receives only the exact confirmation link and keeps other proofs in the browser", async () => {
  const events: string[] = [];
  const site = "https://mychef.dev";
  const send = async (link: string) => {
    const runtime = createNativeRuntime(
      {readRuntime: async () => ({ active:true, online:true, back:false, link })},
      site,
      (event) => {
        if (event.type !== "connection") events.push(event.type === "proof" ? event.entry.kind : event.type);
      },
      "public-app",
    );
    await runtime.wake();
    runtime.stop();
  };
  await send(site + "/app/verify-email#" + proof);
  for (const suffix of ["signup", "reset-password", "change-email", "verify-email?next=1",
    "%76erify-email", "open/../verify-email", "verify-email/"]) {
    await send(site + "/app/" + suffix + "#" + proof);
  }
  expect(events).toEqual(["verify-email", ...Array(7).fill("invalid-link")]);
});
