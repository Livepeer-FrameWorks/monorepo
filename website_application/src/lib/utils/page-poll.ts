export type PagePoll = {
  start(): void;
  stop(): void;
  readonly stopped: boolean;
};

/**
 * Repeats `run` for as long as a page is open and what it shows exists.
 *
 * stop() is final. Pages start polling only after their first load, and a page
 * left during that load is destroyed before start() is reached: a timer
 * started then would run until the tab is reloaded.
 */
export function createPagePoll(run: () => unknown, intervalMs: number): PagePoll {
  let timer: ReturnType<typeof setInterval> | null = null;
  let stopped = false;
  return {
    start() {
      if (stopped || timer) return;
      timer = setInterval(() => void run(), intervalMs);
    },
    stop() {
      stopped = true;
      if (timer) clearInterval(timer);
      timer = null;
    },
    get stopped() {
      return stopped;
    },
  };
}

type QueryErrors = readonly { message: string; extensions?: unknown }[] | null | undefined;

/** Whether a query was refused because the resource does not exist, unlike a failure worth retrying. */
export function isNotFound(errors: QueryErrors): boolean {
  return (errors ?? []).some(
    (error) => (error.extensions as { code?: unknown } | null | undefined)?.code === "NOT_FOUND"
  );
}
