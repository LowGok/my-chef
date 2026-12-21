import { AppPrivacyLink } from "./AppPrivacyLink";
import { useEffect, useRef, useState } from "react";
import {
  api,
  isStale,
  message,
  type MenuInput,
  type PlannerAllow,
  type PlannerNotice,
  type PlannerIntent,
} from "./api";
import { Alert } from "./components";
import { plannerPath } from "./planner-permission";
import { dateLabel } from "./dates";
import { secureUUID } from "./secure-uuid";

export function PlannerPermission({
  input,
  correctionMealId,
  onEdit,
  onAllow,
  onDecline,
}: {
  onEdit: () => void;
  onAllow: (handle: string, value: PlannerAllow) => void;
  onDecline: () => void;
} & ({ input: MenuInput; correctionMealId?: never } | { input?: never; correctionMealId: string })) {
  const [request, setRequest] = useState(() => ({
    handle: secureUUID().replaceAll("-", ""),
    includeImages: true,
  }));
  const { handle, includeImages } = request;
  const [notice, setNotice] = useState<PlannerNotice | null>(null);
  const [error, setError] = useState("");
  const [expired, setExpired] = useState(false);
  const chosen = useRef(false);
  const intent: PlannerIntent = input ? { input, includeImages } : { correctionMealId, includeImages };
  useEffect(() => {
    const request = new AbortController();
    api<PlannerNotice>(`${plannerPath(handle)}/prepare`, {
      method: "POST",
      body: JSON.stringify(intent),
      signal: request.signal,
    })
      .then((result) => {
        if (!request.signal.aborted) setNotice(result);
      })
      .catch((failure) => {
        if (!request.signal.aborted && !isStale(failure))
          setError(message(failure));
      });
    return () => request.abort();
  }, [input, correctionMealId, handle, includeImages]);
  useEffect(() => {
    if (!notice) return;
    const timer = setTimeout(
      () => setExpired(true),
      Math.max(0, Date.parse(notice.deadline) - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [notice]);
  const fields = notice?.fields;
  const preferences = fields?.preferences;
  const show = (values: string[]) => values.join(", ") || "None supplied";
  return (
    <section className="notice" aria-label="Permission for this plan">
      <h4>{correctionMealId ? "Share details to correct this dinner?" : "Share details for this plan?"}</h4>
      <label>
        <input
          type="checkbox"
          checked={includeImages}
          onChange={(event) => {
            setNotice(null);
            setError("");
            setExpired(false);
            setRequest({
              handle: secureUUID().replaceAll("-", ""),
              includeImages: event.target.checked,
            });
          }}
        />
        Include recipe images
      </label>
      {fields && preferences && (
        <>
          <p>
            If you allow it, MyChef sends the planning details below, including
            diet and allergies, to Google Gemini to suggest recipes.{" "}
            {notice?.recipients.includes("Cloudinary") &&
              "Google Gemini also receives recipe titles and ingredient names to create images. Cloudinary stores the images and their asset IDs."}
          </p>
          <AppPrivacyLink />
          <dl>
            <dt>Dates</dt>
            <dd>{show(fields.dates.map(dateLabel))}</dd>
            <dt>Household</dt>
            <dd>
              {fields.adults} adults and {fields.children} children
            </dd>
            <dt>Planning settings</dt>
            <dd>
              {fields.maxMinutes} minutes, {fields.budget} budget,{" "}
              {fields.region}, creativity {fields.creativity}, current date{" "}
              {dateLabel(fields.currentDate)}
            </dd>
            <dt>Diet</dt>
            <dd>{show(preferences.diet)}</dd>
            <dt>Allergens</dt>
            <dd>{show(preferences.allergens)}</dd>
            <dt>Dislikes</dt>
            <dd>{show(preferences.dislikes)}</dd>
            <dt>Cooking methods</dt>
            <dd>{show(preferences.technique)}</dd>
            <dt>Effort</dt>
            <dd>{preferences.effort}</dd>
          </dl>
          <p>
            This permission ends at{" "}
            <time dateTime={notice!.deadline}>
              {new Date(notice!.deadline).toLocaleTimeString()}
            </time>
            .
          </p>
        </>
      )}
      {!notice && !error && (
        <p role="status">Preparing the details for review…</p>
      )}
      {expired && (
        <Alert>
          This permission expired. Review a new request to try again.
        </Alert>
      )}
      {error && <Alert>{error}</Alert>}
      <div className="button-row review-actions">
        <button type="button" className="button secondary" onClick={onEdit}>
          {correctionMealId ? "Close" : "Edit request"}
        </button>
        <button
          type="button"
          className="button secondary"
          onClick={() => {
            if (chosen.current) return;
            chosen.current = true;
            onDecline();
          }}
        >
          Continue without sharing
        </button>
        <button
          type="button"
          className="button primary"
          disabled={!notice || expired}
          onClick={() => {
            if (
              !notice ||
              chosen.current ||
              Date.now() >= Date.parse(notice.deadline)
            )
              return;
            chosen.current = true;
            onAllow(handle, {
              ...intent,
              noticeRevision: notice.noticeRevision,
            });
          }}
        >
          {correctionMealId ? "Allow for this correction" : "Allow for this plan"}
        </button>
      </div>
    </section>
  );
}
