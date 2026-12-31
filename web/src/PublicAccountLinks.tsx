import { useState } from "react";
import {
  appOpeningLink,
  openPublicAccountPage,
  publicAccountPages,
  type PublicAccountPage,
} from "./native-app-identity";

export function PublicAccountLink({
  destination,
  children,
}: {
  destination: PublicAccountPage;
  children: string;
}) {
  const [failed, setFailed] = useState(false);
  return (
    <>
      <button
        type="button"
        className="button secondary full"
        onClick={() => {
          setFailed(false);
          void openPublicAccountPage(destination).catch(() => setFailed(true));
        }}
      >
        {children}
      </button>
      {failed && (
        <p role="status">
          Open this address in your browser:{" "}
          <code>{publicAccountPages[destination]}</code>
        </p>
      )}
    </>
  );
}

export function ReturnToApp() {
  if (
    typeof location === "undefined" ||
    location.origin !== new URL(appOpeningLink).origin
  )
    return null;
  return (
    <p>
      <a href={appOpeningLink}>Open MyChef</a> or switch back to the app
      yourself. Sign in there to continue.
    </p>
  );
}
