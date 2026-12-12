import { appPrivacyPolicy, nativeIdentityLane, openNativeAppPrivacyPolicy, reportNativeLinkFailure } from "./native-app-identity";

export function AppPrivacyLink() {
  if (nativeIdentityLane() !== "public-app") return null;
  return (
    <a href={appPrivacyPolicy} onClick={(event) => {
      event.preventDefault();
      void openNativeAppPrivacyPolicy().catch(reportNativeLinkFailure);
    }}>
      Privacy Policy
    </a>
  );
}
