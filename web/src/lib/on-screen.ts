export function watchOnScreen(
  element: Element,
  onChange: (onScreen: boolean) => void,
  {
    threshold,
    rootMargin,
    onIntersect,
  }: {
    threshold?: number | number[];
    rootMargin?: string;
    onIntersect?: (entry: IntersectionObserverEntry) => void;
  } = {},
): () => void {
  let intersecting = false;
  const update = () => onChange(intersecting && document.visibilityState === "visible");
  const observer = new IntersectionObserver(
    (entries) => {
      const entry = entries[entries.length - 1];
      if (!entry) return;
      intersecting = entry.isIntersecting;
      onIntersect?.(entry);
      update();
    },
    { threshold, rootMargin },
  );
  observer.observe(element);
  document.addEventListener("visibilitychange", update);
  return () => {
    observer.disconnect();
    document.removeEventListener("visibilitychange", update);
  };
}
