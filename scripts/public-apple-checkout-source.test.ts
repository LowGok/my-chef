import { expect, test } from "bun:test";
import { createHash } from "node:crypto";
import { readFile } from "node:fs/promises";

const app = new URL("../mobile/ios/App/App/", import.meta.url);

test("only the production iOS checkout source reaches the exact protected routes and StoreKit", async () => {
  const checkout = await readFile(new URL("PublicAppleCheckout.swift", app), "utf8");
  const permit = await readFile(new URL("PublicAppleLaunchPermit.swift", app), "utf8");
  const project = await readFile(new URL("../App.xcodeproj/project.pbxproj", app), "utf8");
  const runtime = await readFile(new URL("NativeRuntime.swift", app), "utf8");
  for (const route of ["offers", "installation/context", "installation/challenge", "installation/enroll", "prepare", "launch",
    "refusal/challenge", "refusal"]) {
    expect(checkout).toContain(`"${route}"`);
  }
  expect(checkout).toContain('"https://mychef.dev/api/native/app/v1/billing/apple/"');
  expect(checkout).toContain("clock_gettime_nsec_np(CLOCK_MONOTONIC_RAW)");
  expect(checkout).toContain("NativeNoRedirectHTTPDelegate()");
  expect(checkout).toContain("NativeAppIdentity.isPublic(lane)");
  expect(checkout).toContain(".appAccountToken(binding)");
  expect(checkout).toContain(".onStorefrontChange { _ in false }");
  expect(checkout).not.toContain("transaction.finish()");
  expect(runtime).not.toContain("billing/apple/");
  expect(permit).toMatch(/try journal\.reserve\(attempt\)[\s\S]+self\.started = now\(\)/);
  expect(checkout).toMatch(/let launch = try Permit\.Request[\s\S]+post\(\.launch/);
  expect(permit).toMatch(/try journal\.recordInvocation\(attempt\)[\s\S]+beforeDeadline[\s\S]+try await store\(\)/);
  for (const file of ["PublicAppleCheckout.swift", "PublicAppleLaunchPermit.swift"]) {
    expect(project).toContain(`${file} in Sources`);
  }
});

test("the Apple fixture uses the same canonical purpose and transcript as the Go verifier", async () => {
  const permit = await readFile(new URL("PublicAppleLaunchPermit.swift", app), "utf8");
  const fixture = await readFile(new URL("../../Verification/PublicAppleLaunchPermitFixture.swift", app), "utf8");
  const server = await readFile(new URL("../internal/billing/apple_cancel_assertion.go", import.meta.url), "utf8");
  const purpose = "mychef.storekit.launch.v1";
  expect(permit).toContain(purpose);
  expect(server).toContain(purpose);
  const ids = [...fixture.matchAll(/UUID\(uuidString: "([0-9a-f-]{36})"\)/g)].map((match) => match[1]);
  expect(ids).toHaveLength(2);
  const transcript = Buffer.from([purpose, "production", ...ids, "monthly", ""].join("\0"));
  const proof = createHash("sha256").update(transcript).update(Uint8Array.from({ length: 32 }, (_, i) => i + 1)).digest("hex");
  expect(fixture).toContain(proof);
  const refusalServer = await readFile(new URL("../internal/billing/public_apple_refusal.go", import.meta.url), "utf8");
  const refusalPurpose = "mychef.public.storekit.refusal.v1";
  expect(permit).toContain(refusalPurpose);
  expect(refusalServer).toContain(refusalPurpose);
  const refusalTranscript = Buffer.from([refusalPurpose, "production", ...ids, "monthly", ""].join("\0"));
  const refusalNonce = createHash("sha256").update(Uint8Array.from({ length: 64 }, (_, i) => i + 1)).digest();
  expect(fixture).toContain(createHash("sha256").update(refusalTranscript).update(refusalNonce).digest("hex"));
});

test("checkout synchronizes protected record bytes and directory entries before sending or invoking", async () => {
  const checkout = await readFile(new URL("PublicAppleCheckout.swift", app), "utf8");
  expect(checkout).toContain("try durableWrite(Data(key.utf8)");
  expect(checkout).toContain("try durableWrite(data, to: markerURL(marker.attempt))");
  const durable = checkout.split("private func durableWrite")[1]?.split("private static func syncDirectory")[0];
  expect(durable).toContain(".atomic, .completeFileProtection");
  expect(durable).toContain("try Self.syncDirectory(directory)");
  expect(durable).toContain("F_FULLFSYNC");
  expect(checkout).toContain("O_RDONLY | O_DIRECTORY | O_CLOEXEC | O_NOFOLLOW");
  expect(checkout).toContain("while fsync(fd) != 0");
});


test("Apple offers and purchase use bounded native entry points outside the general bridge", async () => {
  const checkout = await readFile(new URL("PublicAppleCheckout.swift", app), "utf8");
  const plugin = await readFile(new URL("MyChefNativePlugin.swift", app), "utf8");
  const generic = await readFile(new URL("NativeRuntime.swift", app), "utf8");
  for (const method of ["readPublicAppleOffers", "purchasePublicAppleSubscription", "invalidatePublicAppleCheckout"]) {
    expect(plugin).toContain(`CAPPluginMethod(name: "${method}"`);
  }
  expect(plugin).toContain("UIApplication.willResignActiveNotification");
  expect(plugin).toContain("context.client.availableOffers");
  expect(plugin).toContain("context.client.purchase");
  expect(plugin).toContain("self.checkoutGeneration() == generation");
  expect(checkout).toContain("send(.offers, input: nil");
  expect(checkout).toContain("Product.products(for: terms.offers.map(");
  expect(checkout).toContain("quote.product == product.id");
  expect(checkout).toMatch(/if outcome == \.refusedBeforeInvocation \{[\s\S]+Permit\.refusalDelay[\s\S]+try await reportRefusal/);
  expect(checkout).toMatch(/post\(\.refusal, refusal, bearer: bearer, owner: owner, status: 204\)/);
  expect(plugin).toContain('nativeReply(call, ["status": result.rawValue])');
  expect(generic).not.toContain("billing/apple/");
});


test("Apple checkout retains and consumes the native quote before accepting current store terms", async () => {
  const checkout = await readFile(new URL("PublicAppleCheckout.swift", app), "utf8");
  const permit = await readFile(new URL("PublicAppleLaunchPermit.swift", app), "utf8");
  expect(checkout).toContain("selection.matches(ticket: ticketID, owner: owner, bearer: bearer, generation: generation)");
  expect(checkout).toContain("catalog.identity == selection.catalog");
  expect(checkout).toContain("quote.group == catalog.identity.group");
  expect(checkout).toContain("self.selection = nil");
  expect(permit).toContain("let group: String");
  expect(permit).toContain("let product: String");
});
