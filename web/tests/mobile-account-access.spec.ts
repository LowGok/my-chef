import { expect, test } from "@playwright/test";
import { fakeNative } from "./support/native";

// Model the OS bridge only. Keep the two packaged route evaluators as a separate check.
for (const platform of ["android", "ios"] as const) {
  for (const restricted of [false, true]) {
    test(`${platform} public account / restricted=${restricted}`, async ({
      context,
      page,
      request,
    }) => {
      const refused = new Set<string>();
      let owner = "41";
      let signedIn = false;
      const device = await fakeNative(context, request, {
        platform,
        identityLane: "public-app",
        identityActive: true,
        ordinary(method, path, authenticated) {
          // Baseline intersection of the public Java and Swift method allowlists.
          if (/^(analytics|favorite-weeks|favorites|email\/)/.test(path)) {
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
            restricted && owner === "41"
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
          if (path === "login") signedIn = true;
          if (path === "login" || path === "refresh")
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
      await login();
      await expect(restricted ? challenge : profile).toBeVisible();
      await page.reload();
      await expect(restricted ? challenge : profile).toBeVisible();
      if (restricted) {
        await expect(profile).toHaveCount(0);
        await challenge.click();
        await expect
          .poll(() => refused.has("POST email/verification/resend"))
          .toBe(true);
      } else {
        await profile.click();
        await page
          .locator("summary")
          .filter({ hasText: "Help & support" })
          .click();
      }
      await expect(
        page.locator('a[href^="mailto:"][href$=".invalid"]:visible'),
      ).toHaveCount(1);
      signedIn = false;
      device.identityPolicy(false);
      await device.runtime({ active: false });
      await device.runtime({ active: true });
      await expect(profile).toHaveCount(0);
      await expect(challenge).toHaveCount(0);
      await page.reload();
      await expect(page.locator("input[type=password]")).toHaveCount(0);
      owner = "42";
      device.identityPolicy(true);
      await page.reload();
      await login();
      await profile.click();
      await expect(page.locator("body")).not.toContainText(
        "41@fixture.mychef.test",
      );
      expect([...refused].sort()).toEqual([
        "GET analytics/preferences",
        "GET favorite-weeks",
        "GET favorites",
        ...(restricted ? ["POST email/verification/resend"] : []),
      ]);
    });
  }
}
