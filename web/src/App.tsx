import {
  nativeIdentityEvent,
  nativeIdentityLane,
  publicNativeAdmission,
  refreshNativeIdentity,
} from "./native-app-identity";
import { enableReminderDevice, hasReminderBridge, listenForReminderOpen, reminderDeviceActive } from "./reminder-device";
import {
  takeNativeProof,
  peekNativeProof,
  forgetNativeProof,
  nativeProofEvent,
  nativeBackEvent,
  nativeResumeEvent,
  nativePurchaseEvent,
  nativeStoreForegroundEvent,
  nativeStoreReachable,
  nativeAppOpenEvent,peekNativeAppOpen,takeNativeAppOpen,
} from "./native-runtime";
import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { flushSync } from "react-dom";
import { isNativeTransport, completePlatformErasure } from "./platform";
import {
  api,
  browserSignInKey,
  completeLocalLogout,
  APIError,
  getSession,
refreshAnalyticsPreference,
  forgetSession,
  isStale,
  sessionEpoch,
  sessionHasAccount,
  personalAccountReady,
  SESSION_LOST,
  message,
  type Menu,
  type MenuInput,
  type Operation,
  type PlanningStatus,
  type PlannerAllow,
  type PlannerRequestStatus,
  type Profile,
  type Recipe,
  type RecipePage,
  type Session,
} from "./api";
import { AccountLifecycle, ProfileForm, Welcome } from "./Account";
import { Feedback, RecipeRating } from "./Feedback";
import {
  EmailProofPage,
  readEmailProof,
  VerificationRequired,
} from "./EmailVerification";
import {
  Alert,
  Brand,
  Field,
  FoodPlaceholder,
  Icon,
  Startup,
} from "./components";
import { addDays, dateLabel, monday, today } from "./dates";
import { Planner } from "./Planner";
import { PlannerPermission } from "./PlannerPermission";
import { confirmedCalendar, PlanningZoneForm } from "./PlanningZone";
import { PlannerImageSuppression } from "./RecipeImage";
import { plannerPath, readPlannerPointer, type PlannerPointer } from "./planner-permission";
import { PasswordRecovery, readRecoveryProof } from "./PasswordRecovery";
import { Favorites, QueuedFavorites } from "./Favorites";
import { RecipeCard, RecipeDetail } from "./Recipes";
import {
  MyRecipesSection,
  PersonalCopyAction,
  PersonalRecipes,
} from "./PersonalRecipes";
import {
  cachedOwner,
  offlineOwner,
  loadShoppingCache,
  hasPendingShopping,
  localShoppingSignOut,
  signedOut,
  logoutPending,
  suspendShoppingOwner,
  resumeShoppingOwner,
  shoppingLogoutIntentKey,
} from "./shopping-cache";
import { Shopping, BackgroundShoppingSync } from "./Shopping";
import {
  billingVerifiedEvent,
  nativeBillingFlow,
} from "./native-billing-client";
import { validDate } from "./validation";

const readProofEntry = () =>
  peekNativeProof() ?? readRecoveryProof() ?? readEmailProof();

function pushAppHistory(url: string) {
  const state = isNativeTransport()
    ? { _mychefDepth: (Number(history.state?._mychefDepth) || 0) + 1 }
    : {};
  history.pushState(state, "", url);
}

export function App() {
  const [favoriteRevision, setFavoriteRevision] = useState(0);
  const [verificationRequired, setVerificationRequired] = useState(false);
  const [proofEntry, setProofEntry] = useState(readProofEntry);
  const [proofRevision, setProofRevision] = useState(0);
  useLayoutEffect(() => {
    if (peekNativeProof()) {
      forgetNativeProof();
      history.replaceState(history.state, "", "/app/" + proofEntry!.kind);
    }
    if (proofEntry && location.hash)
      history.replaceState(history.state, "", location.pathname);
  }, [proofEntry]);
  useLayoutEffect(() => {
    if (!proofEntry) return;
    const leave = () => {
      viewEpoch.current++;
      flushSync(() => setProofEntry({ kind: proofEntry.kind, proof: "" }));
    };
    window.addEventListener("pagehide", leave);
    return () => window.removeEventListener("pagehide", leave);
  }, [proofEntry?.kind]);
  const [user, setUser] = useState<Profile | null>(null),
    [booting, setBooting] = useState(true),
    [error, setError] = useState("");
  const activeAccount = useRef<Profile | null>(null);
  useEffect(() => {
    const failed = () => {if(nativeIdentityLane()==="preview")setError("This link could not be opened.");};
    window.addEventListener("mychef-native-link-error", failed);
    return () => window.removeEventListener("mychef-native-link-error", failed);
  }, []);
  activeAccount.current = user;
  const [offlineOnly, setOfflineOnly] = useState(false),
    [deviceSigningOut, setDeviceSigningOut] = useState(false),
    [discardDialog, setDiscardDialog] = useState(false),
    [draftBackOpen, setDraftBackOpen] = useState(false);
  const [search, setSearch] = useState(
    () => new URLSearchParams(location.search),
  );
  const [recipes, setRecipes] = useState<Recipe[]>([]),
    [detail, setDetail] = useState<Recipe | null>(null),
    [loading, setLoading] = useState(false),
    [planning, setPlanning] = useState(false);
  const [operation, setOperation] = useState<Operation | null>(null),
    [submitting, setSubmitting] = useState(false),
    [pending, setPending] = useState<PlannerPointer | null>(null),
    [pollPaused, setPollPaused] = useState(false),
    [pollEpoch, setPollEpoch] = useState(0);
  const [providerFree, setProviderFree] = useState(false);
  const [showCatalogueUnavailable, setShowCatalogueUnavailable] = useState(false);
  const [cancellingPlanner, setCancellingPlanner] = useState(false);
  const plannerAction = useRef(0);
  const openedPlannerMenu = useRef("");
  const plannerReviewInput = useRef<MenuInput | null>(null);
  const [correctionReviewId, setCorrectionReviewId] = useState<string | null>(null);
  const [nextOffset, setNextOffset] = useState<number | null>(null),
    [reload, setReload] = useState(0),
    [imagePolls, setImagePolls] = useState(0);
  const [planningInput, setPlanningInput] = useState<MenuInput | null>(null);
  const [planningStatus, setPlanningStatus] = useState<
    PlanningStatus | null | undefined
  >(undefined);
  const [calendarError, setCalendarError] = useState("");
  const [refreshCalendar, setRefreshCalendar] = useState(0);
  const calendarRead = useRef(0);
  const calendar = confirmedCalendar(planningStatus);
  const canBrowse = offlineOnly || planningStatus === null || !!calendar;

  const billingEpoch = sessionEpoch();
  useEffect(() => {
    if (
      !isNativeTransport() ||
      !user ||
      offlineOnly ||
      proofEntry ||
      verificationRequired ||
      !personalAccountReady()
    )
      return;
    const flow = nativeBillingFlow();
    if (!flow) return;
    let current = true;
    let checking = false;
    let again = false;
    const check = async () => {
      if (
        !current ||
        !nativeStoreReachable() ||
        sessionEpoch() !== billingEpoch ||
        !personalAccountReady() ||
        signedOut()
      )
        return;
      if (checking) {
        again = true;
        return;
      }
      checking = true;
      try {
        if (
          (await flow.discover()) === "verified" &&
          current &&
          sessionEpoch() === billingEpoch
        ) {
          window.dispatchEvent(new Event(billingVerifiedEvent));
        }
      } catch {
        // No purchase is assumed complete. The next foreground or explicit
        // restore can retry after the store or private server is reachable.
      } finally {
        checking = false;
        if (again) {
          again = false;
          void check();
        }
      }
    };
    const wake = () => void check();
    const verified = () => {
      if (current && sessionEpoch() === billingEpoch && personalAccountReady())
        setRefreshCalendar((revision) => revision + 1);
    };
    window.addEventListener(billingVerifiedEvent, verified);
    window.addEventListener(nativeStoreForegroundEvent, wake);
    window.addEventListener(nativePurchaseEvent, wake);
    wake();
    return () => {
      current = false;
      window.removeEventListener(billingVerifiedEvent, verified);
      window.removeEventListener(nativeStoreForegroundEvent, wake);
      window.removeEventListener(nativePurchaseEvent, wake);
    };
  }, [
    billingEpoch,
    user?.id,
    user?.accountInstance,
    offlineOnly,
    proofEntry,
    verificationRequired,
  ]);

  useEffect(() => {
    if (!user || offlineOnly) return;
    if (nativeIdentityLane() === "public-app" && publicNativeAdmission().mode === "reviewer") {
      setPlanningStatus(null);
      setCalendarError("");
      return;
    }
    let active = true;
    const owner = user.id;
    const started = sessionEpoch();
    const loadCalendar = async () => {
      const read = ++calendarRead.current;
      const current = () =>
        active &&
        activeAccount.current?.id === owner &&
        started === sessionEpoch() &&
        read === calendarRead.current;
      try {
        const value = await api<PlanningStatus>("/planning");
        if (current()) {
          setPlanningStatus(value);
          setCalendarError("");
        }
      } catch (err) {
        if (!current() || isStale(err)) return;
        if (err instanceof APIError && err.status === 404) {
          setPlanningStatus(null);
          setCalendarError("");
        } else {
          setCalendarError(message(err));
        }
      }
    };
    void loadCalendar();
    const timer = setInterval(loadCalendar, 60_000);
    window.addEventListener("focus", loadCalendar);
    window.addEventListener("online", loadCalendar);
    window.addEventListener(nativeResumeEvent, loadCalendar);
    return () => {
      active = false;
      clearInterval(timer);
      window.removeEventListener("focus", loadCalendar);
      window.removeEventListener("online", loadCalendar);
      window.removeEventListener(nativeResumeEvent, loadCalendar);
    };
  }, [user?.id, user?.accountInstance, offlineOnly, refreshCalendar]);

  function acceptCalendar(value: PlanningStatus) {
    ++calendarRead.current;
    setPlanningStatus(value);
    setCalendarError("");
    setReload((v) => v + 1);
  }
  const signOutDialog = useRef<HTMLDialogElement>(null);
  const draftBackDialog = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    if (discardDialog && !signOutDialog.current?.open)
      signOutDialog.current?.showModal();
    if (!discardDialog && signOutDialog.current?.open)
      signOutDialog.current.close();
  }, [discardDialog]);
  useEffect(() => {
    const dialog = draftBackDialog.current;
    if (draftBackOpen && dialog && !dialog.open) dialog.showModal();
  }, [draftBackOpen]);
  const swipeTransition = useRef<ViewTransition | null>(null);
  const swipeAnimation = useRef<Animation | null>(null);
  const swipeStart = useRef<{ x: number; y: number; time: number } | null>(
    null,
  );
  const resumed = useRef(""),
    sending = useRef(false);
  const viewEpoch = useRef(0),
    morePending = useRef(false);
  const personalDirty = useRef(false);
  const activeURL = useRef(location.pathname + location.search);
  activeURL.current = location.pathname + location.search;
  const requestRecovery = search.get("view") === "forgot-password";
  const recoveryView =
    proofEntry?.kind === "reset-password" || (!proofEntry && requestRecovery);
  useLayoutEffect(() => {
    if (!recoveryView) return;
    const onSignIn = (event: StorageEvent) => {
      if (event.key !== browserSignInKey || !event.newValue) return;
      viewEpoch.current++;
      forgetSession();
      flushSync(() => {
        setProofEntry(null);
        setBooting(true);
      });
      // Boot from the shared cookie in the current signed-in session.
      location.replace("/app/");
    };
    window.addEventListener("storage", onSignIn);
    return () => window.removeEventListener("storage", onSignIn);
  }, [recoveryView]);
  const requestedWeek = search.get("week") ?? "";
  const defaultWeek =
    !offlineOnly && calendar ? calendar.firstWeek : monday(today());
  const week = validDate(requestedWeek)
      ? !offlineOnly && calendar
        ? monday(requestedWeek) >= calendar.firstWeek &&
          monday(requestedWeek) <= calendar.lastWeek
          ? monday(requestedWeek)
          : defaultWeek
        : requestedWeek
      : defaultWeek,
    shoppingView = search.get("view") === "shopping",
    feedbackView = search.get("view") === "feedback",
    personalView = search.get("view") === "my-recipes",
    profileView =
      search.get("view") === "profile" || feedbackView || personalView,
    reportId = search.get("report") ?? undefined,
    key = user ? `mychef.pending.${user.id}` : "";
  function navigate(values: Record<string, string | undefined>) {
    if (
      personalDirty.current &&
      !window.confirm("Discard your unsaved recipe changes?")
    )
      return false;
    personalDirty.current = false;
    viewEpoch.current++;
    morePending.current = false;
    const params = new URLSearchParams();
    Object.entries(values).forEach(([k, v]) => {
      if (v) params.set(k, v);
    });
    const query = params.toString();
    pushAppHistory(query ? `/app/?${query}` : "/app/");
    setSearch(params);
    setProofEntry(null);
    setError("");
    setImagePolls(0);
    return true;
  }
  useEffect(()=>{
    if(!user || offlineOnly || proofEntry || verificationRequired)return;
    let disposed=false,opening=false;
    const open=()=>{
      if(opening || !peekNativeAppOpen())return;
      opening=true;
      void refreshNativeIdentity().then(allowed=>{
        if(!disposed && allowed && takeNativeAppOpen())navigate({});
      }).finally(()=>{opening=false;});
    };
    window.addEventListener(nativeAppOpenEvent,open);
    window.addEventListener(nativeIdentityEvent,open);
    open();
    return()=>{disposed=true;window.removeEventListener(nativeAppOpenEvent,open);window.removeEventListener(nativeIdentityEvent,open);};
  },[user?.accountInstance,offlineOnly,proofEntry,verificationRequired]);
  useEffect(() => {
    if (!user || offlineOnly || !hasReminderBridge()) return;
    let live = true;
    void api<{ deviceEnabled: boolean; current: boolean; advance: boolean }>("/planning-reminders").then((value) => {
      if (live && !reminderDeviceActive() && value.deviceEnabled && (value.current || value.advance)) return enableReminderDevice(false);
    }).catch(() => undefined);
    return () => { live = false; };
  }, [user?.accountInstance, offlineOnly]);
  useEffect(() => {
    if (!user || offlineOnly || proofEntry) return;
    return listenForReminderOpen(
      (target) => { if (validDate(target)) navigate({ week: target }); },
      () => setError("This planning reminder is no longer available."),
    );
  }, [user?.accountInstance, offlineOnly, proofEntry]);
  useEffect(() => {
    if (feedbackView) window.scrollTo({ top: 0, left: 0, behavior: "instant" });
  }, [feedbackView, reportId]);
  useEffect(() => {
    if (search.get("recipe") && detail?.id === search.get("recipe"))
      window.scrollTo({ top: 0, left: 0, behavior: "instant" });
  }, [search.get("recipe"), detail?.id]);
  function swipeNavigate(next: string, direction: "left" | "right") {
    const epoch = sessionEpoch(),
      view = viewEpoch.current;
    const update = () => {
      if (epoch === sessionEpoch() && view === viewEpoch.current)
        flushSync(() =>
          navigate({ view: next === "meals" ? undefined : next, week }),
        );
    };
    swipeTransition.current?.skipTransition();
    swipeAnimation.current?.cancel();
    if (matchMedia("(prefers-reduced-motion: reduce)").matches) {
      update();
      return;
    }
    document.documentElement.dataset.swipeDirection = direction;
    if (typeof document.startViewTransition === "function") {
      const transition = document.startViewTransition(update);
      swipeTransition.current = transition;
      void transition.ready.catch(() => {});
      void transition.finished
        .catch(() => {})
        .finally(() => {
          if (swipeTransition.current === transition)
            swipeTransition.current = null;
        });
    } else {
      update();
      const content = document.querySelector(".workspace");
      if (content)
        swipeAnimation.current = content.animate(
          [
            {
              transform: `translateX(${direction === "left" ? "35%" : "-35%"})`,
              opacity: 0.35,
            },
            { transform: "translateX(0)", opacity: 1 },
          ],
          { duration: 260, easing: "cubic-bezier(.2,.8,.2,1)" },
        );
    }
  }
  function clearPrivateState() {
    forgetNativeProof();
    personalDirty.current = false;
    setDraftBackOpen(false);
    swipeTransition.current?.skipTransition();
    swipeAnimation.current?.cancel();
    setRecipes([]);
    setDetail(null);
    setOperation(null);
    setPending(null);
    setPlanning(false);
    setPlanningInput(null);
    ++calendarRead.current;
    setPlanningStatus(undefined);
    setCalendarError("");
    setProviderFree(false);
    setShowCatalogueUnavailable(false);
    setCancellingPlanner(false);
    plannerAction.current++;
    plannerReviewInput.current = null;
    setCorrectionReviewId(null);
    setNextOffset(null);
    resumed.current = "";
    sending.current = false;
    setSubmitting(false);
    setPollPaused(false);
    morePending.current = false;
  }
  function enterRestricted() {
    suspendShoppingOwner();
    clearPrivateState();
    setUser(null);
    setOfflineOnly(false);
    setVerificationRequired(true);
  }
  function requireSignIn() {
    forgetSession();
    suspendShoppingOwner();
    clearPrivateState();
    setUser(null);
    setVerificationRequired(false);
    setOfflineOnly(false);
  }
  function signedIn(value: Session) {
    if (signedOut()) return;
    if (value.verificationRequired) {
      enterRestricted();
      navigate({});
      return;
    }
    setVerificationRequired(false);
    const saved = cachedOwner();
    if (saved && value.user && saved.profile.id !== value.user.id) {
      suspendShoppingOwner();
      forgetSession();
      setError("Sign out of the saved account before switching accounts.");
      return;
    }
    if (value.user) resumeShoppingOwner(value.user.id);
    setOfflineOnly(false);
    clearPrivateState();
    setUser(value.user);
    navigate({});
  }
  function leaveCurrentView() {
    if (Number(history.state?._mychefDepth) > 0) history.back();
    else if (location.pathname !== "/app/" || location.search) navigate({});
  }
  useEffect(() => {
    const receive = () => {
      const entry = takeNativeProof();
      if (!entry) return;
      if (
        personalDirty.current &&
        !window.confirm("Discard your unsaved recipe changes?")
      )
        return;
      personalDirty.current = false;
      viewEpoch.current++;
      morePending.current = false;
      setProofRevision((value) => value + 1);
      setProofEntry(entry);
      // Only the non-secret route reaches history; the proof stays in memory.
      pushAppHistory("/app/" + entry.kind);
      setSearch(new URLSearchParams());
      window.scrollTo({ top: 0, left: 0, behavior: "instant" });
    };
    const back = () => {
      const dialog = [
        ...document.querySelectorAll<HTMLDialogElement>("dialog[open]"),
      ].at(-1);
      if (dialog) {
        const cancel = new Event("cancel", { cancelable: true });
        if (dialog.dispatchEvent(cancel)) dialog.close();
        return;
      }
      const field = document.activeElement;
      if (
        field instanceof HTMLInputElement ||
        field instanceof HTMLTextAreaElement ||
        field instanceof HTMLSelectElement
      ) {
        field.blur();
        return;
      }
      if (personalDirty.current) setDraftBackOpen(true);
      else leaveCurrentView();
    };
    window.addEventListener(nativeProofEvent, receive);
    window.addEventListener(nativeBackEvent, back);
    return () => {
      window.removeEventListener(nativeProofEvent, receive);
      window.removeEventListener(nativeBackEvent, back);
    };
  }, []);
  useEffect(() => {
    const pop = () => {
      if (
        personalDirty.current &&
        !window.confirm("Discard your unsaved recipe changes?")
      ) {
        pushAppHistory(activeURL.current);
        return;
      }
      personalDirty.current = false;
      viewEpoch.current++;
      morePending.current = false;
      const entry = readProofEntry();
      if (entry && location.hash)
        history.replaceState(history.state, "", location.pathname);
      setProofRevision((value) => value + 1);
      setProofEntry(entry);
      setSearch(new URLSearchParams(location.search));
    };
    window.addEventListener("popstate", pop);
    // A second link to the same proof page may only change its fragment.
    const hash = () => {
      if (location.hash && readProofEntry()) pop();
    };
    window.addEventListener("hashchange", hash);
    return () => {
      window.removeEventListener("popstate", pop);
      window.removeEventListener("hashchange", hash);
    };
  }, []);
  useEffect(() => {
    const lost = () => {
      suspendShoppingOwner();
      clearPrivateState();
      setUser(null);
      setVerificationRequired(false);
      setOfflineOnly(false);
      setBooting(false);
      setError(
        "Your session changed or expired. Sign in to the same account to recover pending shopping changes.",
      );
    };
    const sharedLogout = (event: StorageEvent) => {
      if (
        event.key !== shoppingLogoutIntentKey ||
        !event.newValue ||
        !signedOut()
      )
        return;
      forgetSession();
      sessionStorage.removeItem(key);
      clearPrivateState();
      setUser(null);
      setVerificationRequired(false);
      setOfflineOnly(false);
      setBooting(false);
      setDiscardDialog(false);
      setError("");
      navigate({});
      if (navigator.onLine) void completeLocalLogout().catch(() => undefined);
    };
    const restored = (event: PageTransitionEvent) => {
      if (!event.persisted) return;
      const previous = activeAccount.current;
      const saved = cachedOwner()?.profile;
      const changed =
        !previous ||
        !saved ||
        previous.id !== saved.id ||
        previous.accountInstance !== saved.accountInstance;
      if (signedOut() || changed) {
        const reloadAccount = !signedOut();
        flushSync(() => {
          requireSignIn();
          setBooting(reloadAccount);
          setDiscardDialog(false);
          setError("");
        });
        if (reloadAccount) location.reload();
      }
    };
const resumeAnalytics=()=>{if(document.visibilityState==="visible"&&sessionHasAccount()&&!signedOut())void refreshAnalyticsPreference().catch(()=>undefined)};
 document.addEventListener("visibilitychange",resumeAnalytics);
 window.addEventListener(nativeResumeEvent,resumeAnalytics);
 window.addEventListener("pageshow",resumeAnalytics);
    window.addEventListener("pageshow", restored);
    window.addEventListener(SESSION_LOST, lost);
    window.addEventListener("storage", sharedLogout);
    return () => {
document.removeEventListener("visibilitychange",resumeAnalytics);
 window.removeEventListener(nativeResumeEvent,resumeAnalytics);
 window.removeEventListener("pageshow",resumeAnalytics);
      window.removeEventListener("pageshow", restored);
      window.removeEventListener(SESSION_LOST, lost);
      window.removeEventListener("storage", sharedLogout);
    };
  }, []);
  useEffect(() => {
    let active = true;
    async function boot() {
      if (signedOut()) {
        try {
          if (navigator.onLine) {
            await completeLocalLogout();
            if (readProofEntry() || search.get("view") === "forgot-password")
              await getSession();
          }
        } catch {
          if (active)
            setError(
              "Server sign-out is pending. Reconnect and retry before signing in.",
            );
        } finally {
          if (active) setBooting(false);
        }
        return;
      }
      try {
        const value = await getSession();
        if (!active || signedOut()) return;
        if (value.verificationRequired) {
          enterRestricted();
          return;
        }
        const saved = cachedOwner();
        if (saved && value.user?.id !== saved.profile.id) {
          suspendShoppingOwner();
          setUser(null);
          setError(
            "Sign in to the saved account to recover your shopping changes, or sign out to switch accounts.",
          );
          return;
        }
        if (value.user) resumeShoppingOwner(value.user.id);
        setUser(value.user);
      } catch (err) {
        if (!active) return;
        const saved = offlineOwner();
        if (
          err instanceof APIError &&
          err.status === 0 &&
          !readProofEntry() &&
          search.get("view") !== "forgot-password" &&
          saved &&
          loadShoppingCache(saved.profile.id, saved.week)
        ) {
          setUser(saved.profile);
          setOfflineOnly(true);
          navigate({ view: "shopping", week: saved.week });
        } else
          setError(
            err instanceof APIError && err.status === 0
              ? "Connect to load your shopping list for the first time."
              : message(err),
          );
      } finally {
        if (active) setBooting(false);
      }
    }
    void boot();
    const online = async () => {
      if (signedOut()) {
        try {
          await completeLocalLogout();
          if (active) setError("");
        } catch {
          if (active)
            setError("Server sign-out is pending. Retry before signing in.");
        }
        return;
      }
      const saved = offlineOwner();
      if (!saved) return;
      try {
        const value = await getSession();
        if (!active || signedOut()) return;
        if (value.verificationRequired) {
          enterRestricted();
          return;
        }
        if (value.user?.id !== saved.profile.id) {
          suspendShoppingOwner();
          clearPrivateState();
          setUser(null);
          setError(
            "Your saved shopping list is hidden until the same account signs in.",
          );
          return;
        }
        setOfflineOnly(false);
        setUser(value.user);
      } catch {
        /* The saved list remains available during transport failure. */
      }
    };
    window.addEventListener("online", online);
    window.addEventListener(nativeResumeEvent, online);
    return () => {
      active = false;
      window.removeEventListener("online", online);
      window.removeEventListener(nativeResumeEvent, online);
    };
  }, []);
  function reviewPlannerConflict(input: MenuInput) {
    sessionStorage.removeItem(key);
    setPending(null);
    setOperation(null);
    setPlanningInput(input);
    setPlanning(true);
    setError("Your week has changed. Review your menu again to choose whether to replace it.");
  }

  function applyPlannerStatus(value: PlannerPointer, status: PlannerRequestStatus) {
    if (status.operation?.errorCode === "menu_exists" && plannerReviewInput.current) {
      reviewPlannerConflict(plannerReviewInput.current);
      return true;
    }
    if (status.operation) setOperation(status.operation);
    if (status.operation?.status === "succeeded" && status.operation.menuId &&
        openedPlannerMenu.current !== status.operation.menuId) {
      openedPlannerMenu.current = status.operation.menuId;
      if (calendar || value.correction) setReload((v) => v + 1);
      navigate({ menu: calendar || value.correction ? undefined : status.operation.menuId, week: value.week });
    }
    const terminal = ["cancelled", "expired", "completed", "interrupted"].includes(status.state);
    if (terminal) {
      if (value.correction && status.operation?.status === "failed") {
        setError(status.operation.errorMessage ?? "The dinner could not be corrected.");
        setOperation(null);
      }
      sessionStorage.removeItem(key);
      setPending(null);
      setPollPaused(false);
      if (status.state === "expired" || status.state === "cancelled") {
        setProviderFree(true);
        if (!status.operation || status.operation.status !== "succeeded") setOperation(null);
        setError(status.state === "expired" ? "Permission for this plan expired." : "Permission for this plan is closed.");
      }
    }
    return terminal;
  }

  async function submitPlanner(handle: string, value: PlannerAllow, correctionDate?: string) {
    if (!user || offlineOnly || sending.current || pending) return;
    const owner = user.accountInstance || user.id;
    const day = value.input?.dates[0] ?? correctionDate;
    if (!day || !validDate(day)) return;
    const pointer: PlannerPointer = { key: handle, week: monday(day), owner, correction: value.correctionMealId ? true : undefined };
    const started = sessionEpoch();
    const action = ++plannerAction.current;
    try {
      sessionStorage.setItem(key, JSON.stringify(pointer));
    } catch {
      setError("Request recovery storage is unavailable. Try again after storage is restored.");
      return;
    }
    plannerReviewInput.current = value.input ?? null;
    sending.current = true;
    setSubmitting(true);
    setPollPaused(false);
    setError("");
    setProviderFree(false);
    setShowCatalogueUnavailable(false);
    setOperation(null);
    setPlanning(false);
    setCorrectionReviewId(null);
    setPending(pointer);
    const reply = new AbortController();
    const timeout = setTimeout(() => reply.abort(), 12_000);
    try {
      const result = await api<PlannerRequestStatus>(`${plannerPath(handle)}/allow`, {
        method: "POST",
        body: JSON.stringify(value),
        signal: reply.signal,
      });
      if (started === sessionEpoch() && action === plannerAction.current)
        applyPlannerStatus(pointer, result);
    } catch (failure) {
      if (started === sessionEpoch() && action === plannerAction.current && !isStale(failure)) {
        if (failure instanceof APIError && ([400, 429].includes(failure.status) ||
            ["menu_exists", "favorite_conflict", "favorite_input", "meal_not_found", "correction_unavailable"].includes(failure.code))) {
          if (failure.code === "menu_exists" && value.input) reviewPlannerConflict(value.input);
          else {
            sessionStorage.removeItem(key);
            setPending(null);
            if (value.input) {
              setPlanningInput(value.input);
              setPlanning(true);
            }
            setError(message(failure));
          }
        } else {
          setProviderFree(true);
          setError("The permission outcome is unknown. Check status or cancel this request.");
        }
      }
    } finally {
      clearTimeout(timeout);
      if (started === sessionEpoch()) {
        sending.current = false;
        setSubmitting(false);
      }
    }
  }

  async function cancelPlannerRequest(value: PlannerPointer) {
    if (cancellingPlanner || offlineOnly) return;
    const started = sessionEpoch();
    const action = ++plannerAction.current;
    setProviderFree(true);
    setCancellingPlanner(true);
    try {
      const result = await api<PlannerRequestStatus>(plannerPath(value.key), {method: "DELETE"});
      if (action === plannerAction.current && started === sessionEpoch()) applyPlannerStatus(value, result);
    } catch (failure) {
      if (action === plannerAction.current && started === sessionEpoch() && !isStale(failure)) {
        setPollPaused(true);
        setError("Cancellation could not be confirmed. Check status or try cancelling again.");
      }
    } finally {
      if (started === sessionEpoch()) setCancellingPlanner(false);
    }
  }

  useEffect(() => {
    if (!user || offlineOnly) return;
    const owner = user.accountInstance || user.id;
    if (resumed.current === owner) return;
    resumed.current = owner;
    const pointer = readPlannerPointer(sessionStorage.getItem(key), owner);
    if (pointer) setPending(pointer);
    else sessionStorage.removeItem(key);
  }, [user?.id, user?.accountInstance, offlineOnly]);

  useEffect(() => {
    if (!user || offlineOnly || !pending || submitting || cancellingPlanner || pollPaused) return;
    let active = true;
    let timer: ReturnType<typeof setTimeout>;
    const pointer = pending;
    const action = plannerAction.current;
    async function poll() {
      try {
        const value = await api<PlannerRequestStatus>(plannerPath(pointer.key));
        if (!active || action !== plannerAction.current) return;
        if (!applyPlannerStatus(pointer, value)) timer = setTimeout(poll, 1000);
      } catch (failure) {
        if (active && action === plannerAction.current && !isStale(failure)) {
          setPollPaused(true);
          setProviderFree(true);
          setError("The permission outcome is unknown. Check status or cancel this request.");
        }
      }
    }
    void poll();
    return () => {active = false; clearTimeout(timer);};
  }, [user?.id, pending?.key, offlineOnly, submitting, cancellingPlanner, pollPaused, pollEpoch]);

  useEffect(() => {
    if (!user || offlineOnly || !canBrowse || profileView || shoppingView)
      return;
    let active = true;
    setLoading(true);
    setError("");
    const id = search.get("recipe"),
      menu = search.get("menu");
    const promise = id
      ? api<Recipe>(`/recipes/${id}`).then((value) => {
          if (active) setDetail(value);
        })
      : menu
        ? api<Menu>(`/menus/${menu}`).then((value) => {
            if (active) {
              setDetail(null);
              setRecipes(value.recipes);
              setNextOffset(null);
            }
          })
        : api<RecipePage>(`/menus?from=${week}&to=${addDays(week, 7)}`).then(
            (value) => {
              if (active) {
                setDetail(null);
                setRecipes(value.recipes);
                setNextOffset(value.nextOffset);
              }
            },
          );
    promise
      .catch((err) => {
        if (active && !isStale(err)) {
          setError(message(err));
        }
      })
      .finally(() => {
        if (active) setLoading(false);
      });
    return () => {
      active = false;
    };
  }, [user?.id, search.toString(), week, canBrowse, reload]);
  useEffect(() => {
    if (
      !user ||
      offlineOnly ||
      shoppingView ||
      profileView ||
      imagePolls >= 120 ||
      !(
        detail?.imageStatus === "pending" ||
        (!detail && recipes.some((r) => r.imageStatus === "pending"))
      )
    )
      return;
    const timer = setTimeout(() => {
      setImagePolls((v) => v + 1);
      setReload((v) => v + 1);
    }, 2500);
    return () => clearTimeout(timer);
  }, [recipes, detail, imagePolls, profileView]);
  function deletedAccount() {
    sessionStorage.removeItem(key);
    // Clear the document before navigation so its history entry cannot retain
    // the account view for a later back/forward restoration.
    flushSync(() => {
      clearPrivateState();
      setUser(null);
      setVerificationRequired(false);
      setOfflineOnly(false);
      setDiscardDialog(false);
      setError("");
    });
    location.replace(isNativeTransport() ? "/app/" : "/landing/");
  }
  async function logout(discard = false) {
    const owner = user?.id ?? cachedOwner()?.profile.id;
    if (
      !verificationRequired &&
      owner &&
      hasPendingShopping(owner) &&
      !discard
    ) {
      setDiscardDialog(true);
      return;
    }
    localShoppingSignOut(verificationRequired);
    forgetSession();
    if (isNativeTransport()) {
      setDeviceSigningOut(true);
      try {
        await completePlatformErasure();
      } catch {
        setError("Device sign-out did not finish. Tap Sign out to retry.");
        return;
      } finally {
        setDeviceSigningOut(false);
      }
    }
    sessionStorage.removeItem(key);
    clearPrivateState();
    setUser(null);
    setVerificationRequired(false);
    setOfflineOnly(false);
    setDiscardDialog(false);
    navigate({});
    try {
      if (navigator.onLine) await completeLocalLogout();
    } catch {
      setError(
        "You are signed out on this device. Server sign-out will finish when you reconnect; retry before signing in.",
      );
    }
  }
  const discardPrompt = discardDialog && (
    <dialog
      ref={signOutDialog}
      className="replacement-dialog"
      aria-labelledby="shopping-discard-title"
      onCancel={() => setDiscardDialog(false)}
    >
      <h2 id="shopping-discard-title">Unsaved shopping changes</h2>
      <p>
        Some shopping edits have not reached the server. Stay to keep them, or
        discard them and sign out.
      </p>
      <button
        className="button primary"
        autoFocus
        onClick={() => setDiscardDialog(false)}
      >
        Stay
      </button>{" "}
      <button className="button" onClick={() => void logout(true)}>
        Discard changes and sign out
      </button>
    </dialog>
  );
  async function more() {
    if (nextOffset == null || morePending.current) return;
    const started = sessionEpoch(),
      view = viewEpoch.current;
    morePending.current = true;
    try {
      const value = await api<RecipePage>(
        `/menus?from=${week}&to=${addDays(week, 7)}&offset=${nextOffset}`,
      );
      if (started !== sessionEpoch() || view !== viewEpoch.current) return;
      setRecipes((v) => [...v, ...value.recipes]);
      setNextOffset(value.nextOffset);
    } catch (err) {
      if (
        started === sessionEpoch() &&
        view === viewEpoch.current &&
        !isStale(err)
      )
        setError(message(err));
    } finally {
      if (started === sessionEpoch() && view === viewEpoch.current)
        morePending.current = false;
    }
  }
  if (deviceSigningOut) return <Startup message="Signing out…" />;
  if (booting) return <Startup />;
  if (recoveryView)
    return (
      <>
        {discardPrompt}
        {error && <Alert>{error}</Alert>}
        <PasswordRecovery
          key={`${proofEntry ? proofRevision : "request"}:${sessionEpoch()}`}
          entry={proofEntry?.kind === "reset-password" ? proofEntry : undefined}
          signedIn={sessionHasAccount()}
          viewGeneration={() => viewEpoch.current}
          onRequest={() => navigate({ view: "forgot-password" })}
          onSignOut={() => void logout()}
          onExit={() => navigate({})}
          onForgetProof={() =>
            setProofEntry({ kind: "reset-password", proof: "" })
          }
        />
      </>
    );
  if (proofEntry)
    return (
      <>
        {discardPrompt}
        {error && <Alert>{error}</Alert>}
        <EmailProofPage
          key={proofRevision}
          entry={proofEntry}
          restricted={verificationRequired}
          signedIn={!!user}
          onVerified={signedIn}
          onReauthenticate={requireSignIn}
          onSignOut={() => void logout()}
          onExit={() => navigate({})}
        />
      </>
    );
  if (verificationRequired)
    return (
      <>
        <VerificationRequired onSignOut={() => void logout()} />
        <section className="panel restricted-account-data">
          <AccountLifecycle active onDeleted={deletedAccount} />
        </section>
      </>
    );
  if (!user)
    return (
      <>
        {error && <Alert>{error}</Alert>}
        {cachedOwner() && (
          <button className="button" onClick={() => void logout()}>
            Sign out of saved account
          </button>
        )}
        {logoutPending() && (
          <button
            className="button"
            onClick={() =>
              void completeLocalLogout()
                .then(() => setError(""))
                .catch(() =>
                  setError("Server sign-out failed. Reconnect and retry."),
                )
            }
          >
            Retry server sign-out
          </button>
        )}
        {discardPrompt}
        <Welcome
          onSession={signedIn}
          onForgotPassword={() => navigate({ view: "forgot-password" })}
        />
      </>
    );
  const working =
    submitting ||
    (!!operation &&
      ["queued", "running"].includes(operation.status) &&
      !pollPaused);
  return (
    <>
      {discardPrompt}
      {draftBackOpen && (
        <dialog
          ref={draftBackDialog}
          className="replacement-dialog"
          aria-labelledby="draft-back-title"
          onCancel={() => setDraftBackOpen(false)}
        >
          <h2 id="draft-back-title">Discard unsaved recipe changes?</h2>
          <button
            className="button primary"
            autoFocus
            onClick={() => setDraftBackOpen(false)}
          >
            Keep editing
          </button>{" "}
          <button
            className="button"
            onClick={() => {
              personalDirty.current = false;
              setDraftBackOpen(false);
              leaveCurrentView();
            }}
          >
            Discard changes
          </button>
        </dialog>
      )}
      <header className="app-header">
        <Brand
          disabled={offlineOnly}
          onHome={() => {
            if (navigate({ week }))
              window.scrollTo({ top: 0, left: 0, behavior: "instant" });
          }}
        />
      </header>
      <div
        className="app-shell"
        onTouchStart={(event) => {
          swipeStart.current = null;
          if (
            event.touches.length !== 1 ||
            document.querySelector("dialog[open]") ||
            (event.target as Element).closest(
              "button,input,select,textarea,label,a,summary,form,[contenteditable]",
            )
          )
            return;
          const point = event.touches[0];
          if (point.clientX < 24 || point.clientX > window.innerWidth - 24)
            return;
          swipeStart.current = {
            x: point.clientX,
            y: point.clientY,
            time: event.timeStamp,
          };
        }}
        onTouchCancel={() => {
          swipeStart.current = null;
        }}
        onTouchEnd={(event) => {
          const start = swipeStart.current;
          swipeStart.current = null;
          if (
            !start ||
            event.changedTouches.length !== 1 ||
            document.querySelector("dialog[open]")
          )
            return;
          const point = event.changedTouches[0],
            dx = point.clientX - start.x,
            dy = point.clientY - start.y;
          if (
            Math.abs(dx) < 64 ||
            Math.abs(dx) < Math.abs(dy) * 1.5 ||
            event.timeStamp - start.time > 800
          )
            return;
          const pages = offlineOnly
            ? ["shopping", "profile"]
            : ["meals", "shopping", "profile"];
          const current = shoppingView
              ? "shopping"
              : profileView
                ? "profile"
                : "meals",
            index = pages.indexOf(current),
            next = pages[index + (dx < 0 ? 1 : -1)];
          if (next) swipeNavigate(next, dx < 0 ? "left" : "right");
        }}
      >
        <aside className="sidebar">
          <nav aria-label="Main navigation">
            <button
              className={!profileView && !shoppingView ? "active" : ""}
              aria-current={!profileView && !shoppingView ? "page" : undefined}
              disabled={offlineOnly}
              onClick={() => navigate({ week })}
            >
              <Icon name="meal" />
              Meals
            </button>
            <button
              className={shoppingView ? "active" : ""}
              aria-current={shoppingView ? "page" : undefined}
              onClick={() => navigate({ view: "shopping", week })}
            >
              <Icon name="basket" />
              Shopping list
            </button>
            <button
              className={profileView ? "active" : ""}
              aria-current={profileView ? "page" : undefined}
              onClick={() => navigate({ view: "profile", week })}
            >
              <Icon name="person" />
              Profile
            </button>
          </nav>
        </aside>
        <main className="workspace">
          {!shoppingView &&
            cachedOwner()?.profile.id === user.id &&
            hasPendingShopping(user.id) && (
              <BackgroundShoppingSync
                key={`${user.id}/${user.accountInstance}`}
                profile={user}
                week={cachedOwner()!.week}
                onOpen={(next) => navigate({ view: "shopping", week: next })}
              />
            )}
          {error && <Alert>{error}</Alert>}
          {pending && (
            <div className="notice" role="status">
              <p>{operation?.status === "succeeded" ? "Your meals are saved. Image work can still be cancelled." : "You can check or cancel this plan request."}</p>
              <div className="button-row">
                <button className="button secondary" disabled={offlineOnly || cancellingPlanner}
                  onClick={() => {setPollPaused(false); setPollEpoch((v) => v + 1);}}>Check request status</button>
                <button className="button secondary" disabled={offlineOnly || cancellingPlanner}
                  onClick={() => void cancelPlannerRequest(pending)}>{cancellingPlanner ? "Cancelling…" : "Cancel request"}</button>
              </div>
            </div>
          )}
          {!offlineOnly &&
            (profileView || search.get("return") === "profile") && (
              <div hidden={!profileView || feedbackView || personalView}>
                <ProfileForm
                  key={user.id}
                  active={profileView && !feedbackView && !personalView}
                  user={user}
                  onSave={setUser}
                  onDeleted={deletedAccount}
                  onLogout={() => void logout()}
                  onFeedback={() => navigate({ view: "feedback", week })}
                  planningSettings={
                    planningStatus && (
                      <PlanningZoneForm
                        zone={planningStatus.zone}
                        onSaved={acceptCalendar}
                      />
                    )
                  }
                  personalRecipes={
                    <MyRecipesSection
                      onOpen={() => navigate({ view: "my-recipes", week })}
                    />
                  }
                  favorites={
                    <Favorites
                      calendar={calendar}
                      canPlan={canBrowse}
                      key={`${user.id}/${favoriteRevision}`}
                      onOpen={(r) =>
                        navigate({ recipe: r.id, return: "profile", week })
                      }
                      onWeek={(next) => navigate({ week: next })}
                      onCopy={(recipe) =>
                        navigate({ view: "my-recipes", copy: recipe.id, week })
                      }
                    />
                  }
                />
              </div>
            )}
          {!profileView && !canBrowse ? (
            <section className="panel">
              {!planningStatus ? (
                calendarError ? (
                  <>
                    <Alert>{calendarError}</Alert>
                    <button
                      className="button secondary"
                      onClick={() => setRefreshCalendar((n) => n + 1)}
                    >
                      Retry loading calendar
                    </button>
                  </>
                ) : (
                  <p role="status">Loading your planning calendar…</p>
                )
              ) : (
                <>
                  <h2>Confirm your household time zone</h2>
                  <PlanningZoneForm
                    zone={planningStatus.zone}
                    onSaved={acceptCalendar}
                  />
                </>
              )}
            </section>
          ) : shoppingView ? (
            <Shopping
              key={`${user.id}/${user.accountInstance}/${week}`}
              profile={user}
              offlineOnly={offlineOnly}
              firstWeek={offlineOnly ? undefined : calendar?.firstWeek}
              lastWeek={offlineOnly ? undefined : calendar?.lastWeek}
              week={week}
              onWeek={(next) => navigate({ view: "shopping", week: next })}
            />
          ) : personalView && !offlineOnly ? (
            <PersonalRecipes
              calendar={calendar}
              canPlan={canBrowse}
              key={`${user.id}/${sessionEpoch()}/${viewEpoch.current}`}
              copySource={search.get("copy") ?? undefined}
              onCopyResolved={() => {
                const params = new URLSearchParams(search);
                params.delete("copy");
                history.replaceState(history.state, "", `/app/?${params}`);
                setSearch(params);
              }}
              onDirty={(dirty) => {
                personalDirty.current = dirty;
              }}
              onBack={() => navigate({ view: "profile", week })}
              onPlanned={() => setFavoriteRevision((value) => value + 1)}
            />
          ) : feedbackView && !offlineOnly ? (
            <Feedback
              key={`${user.id}/${sessionEpoch()}/${viewEpoch.current}`}
              owner={user.id}
              generation={viewEpoch.current}
              viewGeneration={() => viewEpoch.current}
              recipeId={reportId}
              onBack={() =>
                navigate(
                  reportId
                    ? {
                        recipe: reportId,
                        week,
                        menu: search.get("menu") ?? undefined,
                        return: search.get("return") ?? undefined,
                      }
                    : { view: "profile", week },
                )
              }
            />
          ) : profileView && offlineOnly ? (
            <section className="panel">
              <h2>Profile</h2>
              <p>You’re offline. Connect to manage your profile.</p>
              <button className="button" onClick={() => void logout()}>
                Sign out
              </button>
            </section>
          ) : profileView ? null : detail &&
            detail.id === search.get("recipe") ? (
            <RecipeDetail
              recipe={detail}
              copyAction={
                <PersonalCopyAction
                  key={detail.id}
                  onCopy={() =>
                    navigate({ view: "my-recipes", copy: detail.id, week })
                  }
                />
              }
              correctionAction={
                calendar &&
                /^[1-9][0-9]{0,18}$/.test(detail.id) &&
                validDate(detail.date) &&
                monday(detail.date) >= calendar.firstWeek &&
                monday(detail.date) <= calendar.lastWeek && (
                  <div className="recipe-report">
                    <p className="muted">
                      If this dinner has a verified issue or conflicts with your
                      saved exclusions, MyChef can replace it without using a
                      regular replacement.
                    </p>
                    {correctionReviewId === detail.id ? (
                      <PlannerPermission
                        key={detail.id}
                        correctionMealId={detail.id}
                        onEdit={() => setCorrectionReviewId(null)}
                        onDecline={() => setCorrectionReviewId(null)}
                        onAllow={(handle, value) => void submitPlanner(handle, value, detail.date)}
                      />
                    ) : (
                      <button
                        className="text-button"
                        disabled={working || !!pending || offlineOnly}
                        onClick={() => {
                          setError("");
                          setCorrectionReviewId(detail.id);
                        }}
                      >
                        Check for a correction
                      </button>
                    )}
                  </div>
                )
              }
              onReport={() =>
                navigate({
                  view: "feedback",
                  report: detail.id,
                  week,
                  menu: search.get("menu") ?? undefined,
                  return: search.get("return") ?? undefined,
                })
              }
              rating={
                <RecipeRating
                  key={`${user.id}/${sessionEpoch()}/${viewEpoch.current}/${detail.id}`}
                  owner={user.id}
                  generation={viewEpoch.current}
                  viewGeneration={() => viewEpoch.current}
                  recipeId={detail.id}
                />
              }
              onFavorite={(r) => {
                setDetail(r);
                setFavoriteRevision((v) => v + 1);
              }}
              fromProfile={search.get("return") === "profile"}
              onBack={() =>
                navigate(
                  search.get("return") === "profile"
                    ? { view: "profile", week }
                    : { menu: search.get("menu") ?? undefined, week },
                )
              }
            />
          ) : (
            <>
              <section className="hero">
                <div>
                  <span className="eyebrow">Weekly menu</span>
                  <h2>
                    Hello, {user.firstName}.<br />
                    Let’s plan your week.
                  </h2>
                  <p>A few choices. Meals that fit.</p>
                  <button
                    className="button primary"
                    disabled={working || !!pending}
                    onClick={() => {
                      setPlanning(true);
                      setError("");
                    }}
                  >
                    <Icon name="plus" />
                    Plan a menu
                  </button>
                </div>
                <div className="hero-art">
                  <FoodPlaceholder />
                  <span>
                    Made around you.
                    <br />
                    <strong>Ready for your table.</strong>
                  </span>
                </div>
              </section>
              {working && (
                <div className="progress panel" role="status">
                  <span className="spinner" />
                  <div>
                    <strong>
                      {submitting
                        ? "Checking your request…"
                        : operation?.stage === "saving"
                          ? "Saving your meals…"
                          : operation?.status === "queued"
                            ? "Your menu is in the queue…"
                            : "MyChef is preparing your menu…"}
                    </strong>
                    <p>
                      You can refresh this page. We’ll keep track of your menu
                      while it’s being prepared.
                    </p>
                  </div>
                </div>
              )}
              {operation?.status === "failed" && (
                <Alert>
                  <strong>Your menu could not be completed.</strong>
                  <p>
                    {operation.errorMessage ??
                      "Review the request before trying again."}
                  </p>
                  <button
                    className="button secondary"
                    onClick={() => {
                      sessionStorage.removeItem(key);
                      setPending(null);
                      setOperation(null);
                      setPlanning(true);
                    }}
                  >
                    Plan a new request
                  </button>
                </Alert>
              )}
              {planning && (
                <Planner
                  key={week + "/" + String(calendar?.premium)}
                  calendar={calendar}
                  week={week}
                  preferences={user.preferences}
                  initialInput={planningInput}
                  onCancel={() => setPlanning(false)}
                  onAllow={(handle, value) => void submitPlanner(handle, value)}
                  onDecline={(input) => {
                    setProviderFree(true);
                    setShowCatalogueUnavailable(true);
                    setOperation(null);
                    setPlanning(false);
                    setPlanningInput(null);
                    navigate({ week: monday(input.dates[0]) });
                  }}
                />
              )}
              <PlannerImageSuppression.Provider value={providerFree || planning}>
              <section className="menu-section">
                <div className="section-title">
                  <div>
                    {search.get("menu") && recipes.length > 0 && !loading ? (
                      <span className="menu-complete" role="status">
                        <span aria-hidden="true">✓</span> Menu ready
                      </span>
                    ) : (
                      <span className="eyebrow">Your table</span>
                    )}
                    <h3>
                      {search.get("menu")
                        ? "Your new menu"
                        : `Week of ${dateLabel(week)}`}
                    </h3>
                  </div>
                  <div className="week-picker">
                    <button
                      aria-label="Previous week"
                      disabled={!!calendar && week <= calendar.firstWeek}
                      onClick={() => navigate({ week: addDays(week, -7) })}
                    >
                      ←
                    </button>
                    <Field label="Browse week">
                      <input
                        type="date"
                        value={week}
                        min={calendar?.firstWeek}
                        max={
                          calendar ? addDays(calendar.lastWeek, 6) : undefined
                        }
                        onChange={(e) => {
                          if (validDate(e.target.value))
                            navigate({ week: monday(e.target.value) });
                        }}
                      />
                    </Field>
                    <button
                      aria-label="Next week"
                      disabled={!!calendar && week >= calendar.lastWeek}
                      onClick={() => navigate({ week: addDays(week, 7) })}
                    >
                      →
                    </button>
                  </div>
                </div>
                {showCatalogueUnavailable && (
                  <p className="notice" role="status">Compatible catalogue suggestions are unavailable right now. Your saved meals and Shopping list are still available.</p>
                )}
                <QueuedFavorites
                  key={`${user.id}/${week}/${search.get("menu") ?? ""}`}
                  week={week}
                />
                {loading && !recipes.length ? (
                  <p role="status" className="muted">
                    Loading your recipes…
                  </p>
                ) : recipes.length ? (
                  <>
                    <div className="recipe-grid">
                      {recipes.map((recipe) => (
                        <RecipeCard
                          key={recipe.id}
                          recipe={recipe}
                          todayHighlight={
                            calendar
                              ? calendar.premium
                                ? calendar.today
                                : null
                              : undefined
                          }
                          onOpen={() => {
                            setProviderFree(false);
                            setShowCatalogueUnavailable(false);
                            navigate({
                              recipe: recipe.id,
                              menu: search.get("menu") ?? undefined,
                              week,
                            });
                          }}
                        />
                      ))}
                    </div>
                    {nextOffset != null && (
                      <button
                        className="button secondary load-more"
                        onClick={more}
                      >
                        Load more recipes
                      </button>
                    )}
                  </>
                ) : (
                  <div className="empty-state">
                    <Icon />
                    <h4>No menu saved for this week.</h4>
                    <button
                      className="text-button"
                      onClick={() => setPlanning(true)}
                    >
                      Plan a menu →
                    </button>
                  </div>
                )}
                {recipes.some((r) => r.imageStatus === "unavailable") && (
                  <p className="notice" role="status">
                    Some recipe images are unavailable. Your meals and
                    instructions are saved.
                  </p>
                )}
                {recipes.some((r) => r.imageStatus === "pending") && (
                  <p className="muted small">
                    Your recipes are saved. Images are being prepared
                    separately.
                  </p>
                )}
              </section>
              </PlannerImageSuppression.Provider>
            </>
          )}
          <footer className="app-footer"></footer>
        </main>
      </div>
    </>
  );
}
