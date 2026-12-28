/**
 * The `typescript` option of `@rollup/plugin-typescript` in the npm packages' rollup configs.
 *
 * The plugin compiles through a TypeScript watch program in every build, and closes it when the build ends.
 * TypeScript updates such a program 250 ms after a watched file changes, and closing the program does not cancel
 * that timer: the update then opens every watcher again on the closed program, and they keep `rollup -c` alive for
 * ever. In a one-shot build the program therefore gets a host that watches nothing and has no timers, without which
 * TypeScript schedules no update. `rollup -c --watch` sets ROLLUP_WATCH before it loads the config and keeps the
 * watching host.
 */
export function buildTypescript(typescript) {
  if (process.env.ROLLUP_WATCH === "true") return typescript;
  const watchNothing = () => ({ close() {} });
  return {
    ...typescript,
    createWatchProgram: (host) =>
      typescript.createWatchProgram({
        ...host,
        watchFile: watchNothing,
        watchDirectory: watchNothing,
        setTimeout: undefined,
        clearTimeout: undefined,
      }),
  };
}
