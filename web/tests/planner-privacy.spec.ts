import { expect, test } from "@playwright/test";
import { registerFixture } from "./support/registration";

test("decline keeps the empty Meals and Shopping views usable without submitting generation or fetching remote images", async ({
  page,
}) => {
  await registerFixture(page, {
    firstName: "Planner",
    lastName: "Privacy",
    username: "planner-decline",
    email: "planner-decline@example.test",
    password: "ChefTest2026!",
  });
  const firstParty = new URL(page.url()).origin;
  const remote: string[] = [];
  const admission: string[] = [];
  page.on("request", (request) => {
    const url = new URL(request.url());
    if (url.protocol === "https:" && url.origin !== firstParty)
      remote.push(url.origin);
    if (
      request.method() === "POST" &&
      (/\/planner-permissions\/.+\/allow$/.test(url.pathname) ||
        url.pathname.endsWith("/generations"))
    ) {
      admission.push(url.pathname);
    }
  });
  await page.getByRole("button", { name: "Plan a menu", exact: true }).click();
  await expect(page.getByText("Google Gemini", { exact: false })).toHaveCount(0);
  await page.getByRole("button", { name: "Review menu", exact: true }).click();
  await expect(
    page.getByRole("button", { name: "Allow for this plan", exact: true }),
  ).toBeEnabled();
  await expect(
    page.getByText("to Google Gemini to suggest recipes", { exact: false }),
  ).toBeVisible();
  await page
    .getByRole("button", { name: "Continue without sharing", exact: true })
    .click();
  await expect(
    page.getByText(
      "Compatible catalogue suggestions are unavailable right now.",
      { exact: false },
    ),
  ).toBeVisible();
  await expect(page.getByText("Google Gemini", { exact: false })).toHaveCount(0);
  await expect(
    page.getByRole("heading", { name: "No menu saved for this week." }),
  ).toBeVisible();
  await expect(page.getByRole("link", { name: /catalogue/i })).toHaveCount(0);
  await page
    .getByRole("button", { name: "Shopping list", exact: true })
    .click();
  await expect(
    page.getByRole("heading", { name: "Shopping list.", exact: true }),
  ).toBeVisible();
  expect(admission).toEqual([]);
  expect(remote).toEqual([]);
});
