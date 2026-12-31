import { expect, test } from "@playwright/test";
import { fakeNative } from "./support/native";

// Model the OS bridge only. Keep the two packaged route evaluators as a separate check.
for (const platform of ["android", "ios"] as const) {
  for (const withdrawal of ["refusal", "idle", "stall"] as const) {
    const restricted = withdrawal === "refusal";
    test(`${platform} public account / withdrawal=${withdrawal}`, async ({
      context,
      page,
      request,
    }) => {
      const refused = new Set<string>();
      const accountCalls: string[] = [];
      let resends = 0;
      let confirmations = 0;
      let verified = false;
      let loseResponse = false;
      const link = "https://mychef.dev/app/verify-email#" + "x".repeat(43);
      let owner = "41";
      let signedIn = false;
      let denyCustomerRead = false;
      let refusedReads = 0;
      const device = await fakeNative(context, request, {
        platform,
        identityLane: "public-app",
        identityActive: true,
        initialLink: restricted ? link : undefined,
        ordinary(method, path, authenticated) {
          if (denyCustomerRead && method === "GET" && authenticated &&
              (path === "planning-reminders" || path.startsWith("shopping/"))) {
            refusedReads++;
            // The closed reviewer listener has no ordinary Shopping route.
            if (path.startsWith("shopping/")) return { status: 404, body: "404 page not found" };
            return { status: 403, body: { error: { code: "forbidden" } } };
          }
          if (
            method === "POST" &&
            path === "email/verification/resend" &&
            authenticated &&
            signedIn &&
            restricted &&
            owner === "41"
          ) {
            resends++;
            return { status: 202, body: { status: "accepted" } };
          }
          if (
            method === "POST" &&
            path === "email/verification/confirm" &&
            authenticated &&
            signedIn &&
            restricted &&
            owner === "41"
          ) {
            confirmations++;
            if (loseResponse) {
              // The account committed. Simulate loss before the OS can install replacement credentials.
              signedIn = false;
              verified = true;
              throw new Error("Synthetic reply interrupted");
            }
            verified = true;
          } else if (
            /^(analytics|favorite-weeks|favorites|email\/)/.test(path)
          ) {
            refused.add(
              method + " " + path.replace(/\/\d{4}-\d{2}-\d{2}$/, ""),
            );
            throw new Error("Unsupported public app route");
          }
          const now = Math.floor(Date.now() / 1000);
          const user = {
            id: owner,
            accountInstance: owner.repeat(16),
            firstName: "Synthetic",
            lastName: "Member",
            email: owner + "@fixture.mychef.test",
            username: "customer" + owner,
            servings: 2,
            locale: "en",
            preferences: {
              diet: [],
              dislikes: [],
              allergens: [],
              technique: [],
              effort: "balanced",
            },
            restrictions: [],
            allergies: [],
            excludedIngredients: [],
          };
          const session =
            restricted && !verified && owner === "41"
              ? { user: null, verificationRequired: true }
              : { user };
          const native = {
            accessToken: owner.repeat(32),
            refreshToken: "f".repeat(64),
            accessExpiresUnix: now + 300,
            sessionExpiresUnix: now + 1800,
          };
          if (path === "session" && method === "POST")
            return {
              status: 201,
              body: {
                user: null,
                native: {
                  ...native,
                  accessToken: "c".repeat(64),
                  refreshToken: "d".repeat(64),
                },
              },
            };
          if (method === "POST" && (path === "logout" || path === "account/deletion") && signedIn && authenticated) {
            accountCalls.push(path);
            signedIn = false;
            return {status:200, body: path === "logout" ? {user:null,csrfToken:""} : {deleted:true}};
          }
          if (path === "refresh" && !signedIn)
            return { status: 401, body: { error: { code: "expired" } } };
          if (path === "login") signedIn = true;
          if (
            path === "login" ||
            path === "refresh" ||
            path === "email/verification/confirm"
          )
            return { status: 200, body: { ...session, native } };
          if (path === "session")
            return {
              status: 200,
              body: authenticated && signedIn ? session : { user: null },
            };
          if (
            path === "profile" &&
            authenticated &&
            !session.verificationRequired
          )
            return { status: 200, body: user };
          return {
            status: 404,
            body: { error: { code: "not_found", message: "Outside fixture" } },
          };
        },
      });
      const login = async () => {
        await page
          .locator("input[name=email]:visible")
          .first()
          .fill(owner + "@fixture.mychef.test");
        await page
          .locator("input[type=password]:visible")
          .first()
          .fill("Synthetic release exercise!");
        await page
          .locator("input[type=password]:visible")
          .first()
          .press("Enter");
      };
      const profile = page
        .getByRole("button", { name: "Profile", exact: true })
        .first();
      const challenge = page.getByRole("button", {
        name: "Send verification email",
      });
      await page.goto("/app/");
      if (restricted) {
        await expect(page.getByText(/Sign in to the account that requested/i)).toBeVisible();
        expect(confirmations).toBe(0);
        await page.getByRole("button", { name: "Back to sign in", exact:true }).click();
      }
      await page
        .getByRole("button", { name: "Create account", exact: true })
        .click();
      await page
        .getByRole("button", { name: "Forgot password", exact: true })
        .click();
      expect(device.links()).toEqual([
        "https://mychef.dev/app/?view=signup",
        "https://mychef.dev/app/?view=forgot-password",
      ]);
      await login();
      await expect(restricted ? challenge : profile).toBeVisible();
      await page.reload();
      await expect(restricted ? challenge : profile).toBeVisible();
      if (restricted) {
        await expect(profile).toHaveCount(0);
        await challenge.click();
        await expect.poll(() => resends).toBe(1);
      } else {
        await profile.click();
        await page
          .locator("summary")
          .filter({ hasText: "Help & support" })
          .click();
      }
      const contact = page.getByRole("button", { name: "Contact support" });
      device.failExternal(true);
      await contact.click();
      await expect(
        page.locator("code").filter({ hasText: "https://mychef.dev/support/" }),
      ).toBeVisible();
      device.failExternal(false);
      await page.getByRole("button", { name: "Contact support" }).click();
      expect(device.links().at(-1)).toEqual("https://mychef.dev/support/");
      await expect(page.locator('a[href^="mailto:"]')).toHaveCount(0);
      if (!restricted) {
        await page
          .locator("summary")
          .filter({ hasText: "Account details" })
          .first()
          .click();
        await page
          .getByRole("button", { name: "Request a copy of my data" })
          .click();
        expect(device.links().at(-1)).toEqual("https://mychef.dev/support/");
        await expect(
          page.getByRole("button", { name: "Delete my account" }),
        ).toBeVisible();
        await expect(
          page.getByRole("link", { name: "Privacy Policy" }).first(),
        ).toBeVisible();
        await expect(
          page.getByRole("button", { name: "Sign out", exact: true }),
        ).toBeVisible();
        await page.getByRole("button",{name:"Delete my account", exact:true}).click();
        const dialog = page.getByRole("dialog");
        await expect(dialog.getByText("Download my data first")).toHaveCount(0);
        await expect(dialog.getByRole("button",{name:"Request a copy of my data"})).toBeVisible();
        await dialog.getByRole("button",{name:"Cancel"}).click();
        await expect(dialog).toHaveCount(0);
        await expect(
          page.getByText("Change email address", { exact: true }),
        ).toHaveCount(0);
      }
      if (restricted) {
        await device.runtime({ active: false });
        await device.runtime({ active: true, link });
        await expect(page).not.toHaveURL(/#/);
        const confirm = page.getByRole("button", {
          name: "Verify email",
          exact: true,
        });
        await expect(confirm).toBeVisible();
        expect(confirmations).toBe(0);
        await page.getByRole("button", { name: "Back to MyChef" }).click();
        await expect(challenge).toBeVisible();
        expect(confirmations).toBe(0);
        await device.runtime({ link });
        loseResponse = platform === "ios";
        await confirm.click();
        if (loseResponse) {
          await expect(page.locator("input[name=email]:visible").first()).toBeVisible();
          await expect(profile).toHaveCount(0);
          await login();
        }
        await expect(profile).toBeVisible();
        expect(confirmations).toBe(1);
        await page.reload();
        await expect(profile).toBeVisible();
        expect(confirmations).toBe(1);
      }
      // No wake, restart or 15-second polling tick may supply the missing decision.
      const checks = device.policyReads();
      denyCustomerRead = true;
      if (restricted) {
        await profile.click();
        await expect.poll(() => refusedReads).toBeGreaterThan(0);
        await expect.poll(() => device.policyReads(), { timeout: 2400 }).toBeGreaterThan(checks);
        await expect(profile).toBeVisible();
      }
      const previousReads = refusedReads;
      if (restricted) {
        device.identityPolicy(false, false);
        await page.getByRole("button", { name: "Shopping list", exact: true }).first().click();
        await expect.poll(() => refusedReads).toBeGreaterThan(previousReads);
      } else {
        await profile.click();
        await expect(page.locator("summary").filter({ hasText: "Account details" }).first()).toBeVisible();
        await expect.poll(device.watching, { timeout: 2000 }).toBe(true);
        if (withdrawal === "stall") device.stallPolicy(true);
        device.identityPolicy(false);
        if (withdrawal === "stall") {
          await expect(profile).not.toBeVisible({ timeout: 5600 });
          // The operator reopened the same revision, but this login expired
          // while the decision was unavailable. Never reveal the old view.
          signedIn = false;
          denyCustomerRead = false;
          device.stallPolicy(false);
          device.identityPolicy(true);
          await page.getByRole("button", { name: "Check again" }).click();
          await expect(page.locator("input[type=password]")).toBeVisible({ timeout: 2800 });
          await expect(profile).toHaveCount(0);
          return;
        }
      }
      await expect(page.getByRole("heading", { name: "This MyChef app is paused." })).toBeVisible({ timeout: 2400 });
      signedIn = false;
      denyCustomerRead = false;
      await expect(profile).toHaveCount(0);
      await expect(challenge).toHaveCount(0);
      device.identityPolicy(true);
      await page.getByRole("button", { name: "Check again" }).click();
      await expect(page.locator("input[type=password]")).toBeVisible();
      await expect(profile).toHaveCount(0);
      owner = "42";
      await login();
      await profile.click();
      await page
        .locator("summary")
        .filter({ hasText: "Account details" })
        .first()
        .click();
      await expect(page.locator("body")).toContainText(
        "42@fixture.mychef.test",
      );
      await expect(page.locator("body")).not.toContainText(
        "41@fixture.mychef.test",
      );
      await page.getByRole("link",{name:"Privacy Policy"}).first().click();
      expect(device.links().at(-1)).toEqual("https://mychef.dev/privacy/app/");
      if (restricted) {
        await page.getByRole("button",{name:"Sign out",exact:true}).click();
        await expect.poll(()=>accountCalls).toEqual(["logout"]);
      } else {
        await page.getByRole("button",{name:"Delete my account",exact:true}).click();
        const dialog = page.getByRole("dialog");
        await dialog.locator("input[name=currentPassword]").fill("Synthetic release exercise!");
        await dialog.locator("input[name=confirmation]").fill("DELETE");
        await dialog.getByRole("button",{name:"Permanently delete account",exact:true}).click();
        await expect.poll(()=>accountCalls).toEqual(["account/deletion"]);
      }
      await expect(profile).toHaveCount(0);
      await page.reload();
      await expect(profile).toHaveCount(0);
      expect([...refused]).toEqual([]);
    });
  }
}

test("the public browser handoff reaches the requested form and carries no app authority",async ({page})=>{
  const nativeHeaders: boolean[] = [];
  page.on("request",req=>{
    if (new URL(req.url()).pathname.startsWith("/api/")) {
      nativeHeaders.push(!!req.headers().authorization);
    }
  });
  await page.goto("/app/?view=signup");
  await expect(page.getByLabel("First name",{exact:true})).toBeVisible();
  await expect(page.getByRole("button",{name:"Create my account"})).toBeVisible();
  await expect(page.locator("input[type=password]")).toHaveCount(0);
  await page.goto("/app/?view=forgot-password");
  await expect(page.getByRole("button",{name:"Send reset link"})).toBeVisible();
  expect(nativeHeaders.length).toBeGreaterThan(0);
  expect(nativeHeaders.every(value=>!value)).toBe(true);
});

test("reviewer admission ignores customer email links at launch and on resume", async ({
  context, request, page,
}) => {
  const link = "https://mychef.dev/app/verify-email#" + "x".repeat(43);
  const device = await fakeNative(context, request, {
    identityLane: "public-app",
    reviewerOnly: true,
    initialLink: link,
  });
  await page.goto("/app/");
  const login = page.locator("input[type=password]").first();
  await expect(login).toBeVisible();
  await device.runtime({ active: false });
  await device.runtime({ active: true, link });
  await expect(login).toBeVisible();
  await expect(page.getByText("Check your account")).toHaveCount(0);
  await expect(page.getByRole("button", { name: "Create account" })).toHaveCount(0);
  expect(device.links()).toEqual([]);
});

for (const kind of ["signup", "reset-password"] as const) {
  test(`${kind} lost completion prompts sign-in before another attempt`, async ({ page }) => {
    await page.route("**/api/v1/session", route =>
      route.fulfill({ json: { user: null, csrfToken: "fixture" } }),
    );
    const signup = kind === "signup";
    const path = signup ? "signup" : "password-recovery";
    let submissions = 0;
    await page.route("**/api/v1/" + path + "/complete", route => {
      submissions++;
      return route.abort("connectionreset");
    });
    if (signup) {
      await page.route("**/api/v1/signup/inspect", route =>
        route.fulfill({ json: { firstName: "Fixture", lastName: "Cook", username: "fixture-cook" } }),
      );
    }
    await page.goto("/app/" + kind + "#" + "x".repeat(43));
    await expect(page.locator("input[type=password]")).toHaveCount(2);
    for (const field of await page.locator("input[type=password]").all())
      await field.fill("A disposable synthetic example!");
    await page.getByRole("button", { name: signup ? "Create account" : "Reset password", exact: true }).click();
    await expect(page.getByText(/Try signing in with the password you just chose/)).toBeVisible();
    await expect(page.locator("input[type=password]")).toHaveCount(0);
    expect(submissions).toBe(1);
    expect(new URL(page.url()).hash).toBe("");
  });
}
