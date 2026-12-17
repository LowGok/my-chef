import { expect, test } from "bun:test";
import {
  plannerPath,
  readPlannerPointer,
  plannerImageSource,
} from "./planner-permission";

const key = "a".repeat(32);
const owner = "b".repeat(32);

test("only the handle and week survive an interrupted confirmation", () => {
  const pointer = readPlannerPointer(
    JSON.stringify({ key, owner, week: "2026-12-07" }),
    owner,
  );
  expect(pointer).toEqual({ key, owner, week: "2026-12-07" });
  expect(plannerPath(pointer!.key)).toBe(`/planner-permissions/${key}`);
  expect(
    readPlannerPointer(
      JSON.stringify({ key, owner, input: { region: "private" } }),
      owner,
    ),
  ).toBeNull();
  expect(
    readPlannerPointer(
      JSON.stringify({ key, owner, week: "2026-12-07" }),
      "c".repeat(32),
    ),
  ).toBeNull();
  expect(
    readPlannerPointer(
      JSON.stringify({ key: "legacy-request", owner, week: "2026-12-07" }),
      owner,
    ),
  ).toBeNull();
});

test("decline blocks automatic image URLs and private photo lookups on an empty cache", () => {
  const external = "https://images.fixture.invalid/one";
  const personal = `/api/v1/personal-photos/${key}`;
  expect(plannerImageSource(external, true)).toBeNull();
  expect(plannerImageSource(personal, true)).toBeNull();
  expect(plannerImageSource(external, false)).toBe(external);
  expect(plannerImageSource(personal, false)).toBe(personal);
});
