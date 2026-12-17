import {
  createContext,
  useContext,
  useEffect,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { mediaPlatform } from "./platform-media";
import { FoodPlaceholder } from "./components";

import { plannerImageSource } from "./planner-permission";

export const recipeImage = (url: string | null | undefined) =>
  !!plannerImageSource(url, false);
export const PlannerImageSuppression = createContext(false);

export function RecipeImage({
  url,
  fallback = <FoodPlaceholder />,
}: {
  url: string | null | undefined;
  fallback?: ReactNode;
}) {
  const suppress = useContext(PlannerImageSuppression);
  const source = plannerImageSource(url, suppress);
  const port = mediaPlatform();
  const [src, setSrc] = useState<string | null>(() => (!port ? source : null));
  const invalidated = useRef(false);
  const pending = useRef<AbortController | null>(null);
  const owned = useRef<(() => void) | null>(null);
  useEffect(
    () =>
      port?.subscribe(() => {
        invalidated.current = true;
        pending.current?.abort();
        owned.current?.();
        owned.current = null;
        setSrc(null);
      }),
    [port],
  );
  useEffect(() => {
    const request = new AbortController();
    pending.current = request;
    invalidated.current = false;
    let active = true,
      release: (() => void) | undefined;
    setSrc(null);
    if (!source) return;
    if (!port) {
      setSrc(source);
      return;
    }
    void port
      .loadImage(source, request.signal)
      .then((value) => {
        if (!active || invalidated.current) {
          value.release();
          return;
        }
        release = value.release;
        owned.current = value.release;
        setSrc(value.url);
      })
      .catch(() => {
        if (active) setSrc(null);
      });
    return () => {
      active = false;
      request.abort();
      if (pending.current === request) pending.current = null;
      release?.();
      if (owned.current === release) owned.current = null;
    };
  }, [source, port]);
  return source && src ? (
    <img
      src={src}
      alt=""
      loading="lazy"
      onError={() => {
        owned.current?.();
        owned.current = null;
        setSrc(null);
      }}
    />
  ) : (
    <>{fallback}</>
  );
}
