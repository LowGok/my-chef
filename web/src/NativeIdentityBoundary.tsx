import { AppPrivacyLink } from "./AppPrivacyLink";
import { useEffect, useState, type ReactNode } from "react";
import { Brand } from "./components";
import {
  nativeIdentityAllowed,
  observeNativeAdmission,
  nativeIdentityEvent,
  nativeIdentityChecking,
  nativeIdentitySettledEvent,
  refreshNativeIdentity,
  nativeLinkFailed,
  nativeLinkFailureEvent,
  clearNativeLinkFailure,
  nativeIdentityLane,
  openNativeAppBrowserFallback,
  openNativeSubscriptionManagement,
  publicNativeAdmission,
  readNativeSubscriptionStatus,
  nativeSubscriptionRestoreStore,
  restoreNativeSubscription,
} from "./native-app-identity";

export function NativeSubscriptionStatus() {
  const [action, setAction] = useState<"status" | "restore" | null>(null);
  const [notice, setNotice] = useState("");
  const checking = action !== null;
  const restoreStore = nativeSubscriptionRestoreStore();
  async function check(form: HTMLFormElement, next: "status" | "restore") {
    if (checking) return;
    const data = new FormData(form);
    const email = String(data.get("email") ?? "");
    const password = String(data.get("password") ?? "");
    form.reset();
    setAction(next);
    setNotice("");
    try {
      if (next === "restore") {
        const restored = await restoreNativeSubscription(email, password);
        setNotice(restored ? `Your ${restoreStore} subscription was restored to this MyChef account.`
          : `MyChef could not restore a ${restoreStore} subscription with those details.`);
        return;
      }
      const result = await readNativeSubscriptionStatus(email, password);
      switch (result.state) {
        case "active": setNotice(`Premium is paid through ${new Date(result.paidThrough).toLocaleDateString()}.`); break;
        case "pending": setNotice("MyChef is still verifying this subscription."); break;
        case "ended": setNotice("This subscription has ended."); break;
        case "revoked": setNotice("This subscription is no longer active."); break;
        case "unavailable": setNotice("MyChef could not find a subscription with those details."); break;
      }
    } catch {
      setNotice(next === "restore" ? "MyChef could not restore your subscription. Try again when the service is available."
        : "MyChef could not check your subscription. Try again when the service is available.");
    } finally {
      setAction(null);
    }
  }
  return (
    <details>
      <summary>Check subscription status</summary>
      <form method="post" onSubmit={(event) => {
        event.preventDefault();
        void check(event.currentTarget, "status");
      }} onChange={() => setNotice("")}>
        <label>Email <input name="email" type="email" autoComplete="username" maxLength={254} required disabled={checking} /></label>
        <label>Password <input name="password" type="password" autoComplete="current-password" maxLength={256} required disabled={checking} /></label>
        <button type="submit" disabled={checking}>{action === "status" ? "Checking…" : "Check status"}</button>
        {restoreStore && (
          <button type="button" disabled={checking} onClick={(event) => {
            const form = event.currentTarget.form;
            if (form?.reportValidity()) void check(form, "restore");
          }}>
            {action === "restore" ? "Restoring…" : `Restore ${restoreStore} purchase`}
          </button>
        )}
      </form>
      {notice && <p role="status">{notice}</p>}
    </details>
  );
}

export function NativeIdentityBoundary({ children }: { children: ReactNode }) {
  const [allowed, setAllowed] = useState(nativeIdentityAllowed);
  const [started, setStarted] = useState(allowed);
  const admission = publicNativeAdmission();
  useEffect(() => {
    if (allowed && admission.mode === "open") return observeNativeAdmission();
  }, [allowed, admission]);
  const [publicIdentityKey, setPublicIdentityKey] = useState(() => {
    const publicMode = publicNativeAdmission();
    return publicMode.mode + ":" + (publicMode.revision ?? "");
  });
  const [checking, setChecking] = useState(false);
  const [linkFailed, setLinkFailed] = useState(nativeLinkFailed);
  const [subscriptionLinkFailed, setSubscriptionLinkFailed] = useState(false);
  useEffect(() => {
    const update = () => {
      const next = nativeIdentityAllowed();
      setAllowed(next);
      // Preserve the editor only while a background check is still in flight.
      // After a timeout, even the same revision needs a new customer session.
      if (!next && nativeIdentityLane() === "public-app" && !nativeIdentityChecking())
        setStarted(false);
      if (next) {
        setStarted(true);
        const publicMode = publicNativeAdmission();
        if (nativeIdentityLane() === "public-app")
          setPublicIdentityKey(publicMode.mode + ":" + (publicMode.revision ?? ""));
      }
    };
    window.addEventListener(nativeIdentityEvent, update);
    window.addEventListener(nativeIdentitySettledEvent, update);
    update();
    return () => {
      window.removeEventListener(nativeIdentityEvent, update);
      window.removeEventListener(nativeIdentitySettledEvent, update);
    };
  }, []);
  useEffect(() => {
    const update = () => setLinkFailed(nativeLinkFailed());
    window.addEventListener(nativeLinkFailureEvent, update);
    update();
    return () => window.removeEventListener(nativeLinkFailureEvent, update);
  }, []);
  if (nativeIdentityLane() === "preview") return <>{children}</>;
  return (
    <>
      {started && (
        <div key={publicIdentityKey} hidden={!allowed} inert={!allowed}>
          {children}
        </div>
      )}
      {allowed && linkFailed && (
        <aside className="native-link-fallback" role="alert">
          <p>This link could not be opened.</p>
          <button
            onClick={() => void openNativeAppBrowserFallback().catch(() => undefined)}
          >
            Open in browser
          </button>
          <AppPrivacyLink />
          <button onClick={clearNativeLinkFailure}>Dismiss</button>
        </aside>
      )}
      {!allowed && (
        <main
          className="native-startup-failure native-identity-paused"
          role="status"
        >
          <Brand />
          <h1>This MyChef app is paused.</h1>
          <p>
            Your saved changes remain on this device. Connect to check access,
            or continue in your browser.
          </p>
          <button
            disabled={checking}
            onClick={() => {
              setChecking(true);
              void refreshNativeIdentity().finally(() => setChecking(false));
            }}
          >
            {checking ? "Checking…" : "Check again"}
          </button>
          <button
            onClick={() => void openNativeAppBrowserFallback().catch(() => undefined)}
          >
            Open in browser
          </button>
          <AppPrivacyLink />
          {nativeIdentityLane() === "public-app" && (
            <>
              <button onClick={() => {
                setSubscriptionLinkFailed(false);
                void openNativeSubscriptionManagement().catch(() => setSubscriptionLinkFailed(true));
              }}>
                Manage subscription
              </button>
              <p>MyChef must be available to check your subscription status or restore a purchase.</p>
              {subscriptionLinkFailed && <p role="alert">Open subscriptions in your app store to manage your plan.</p>}
              <NativeSubscriptionStatus />
            </>
          )}
        </main>
      )}
    </>
  );
}
