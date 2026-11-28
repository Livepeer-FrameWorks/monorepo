async function runAttempt(browser, url, remaining) {
  const page = await browser.newPage({ viewport: { width: 1600, height: 1000 } });
  const diagnostics = [];
  let networkChanged = false;
  const recordDiagnostic = (message) => {
    if (diagnostics.length < 20) diagnostics.push(message.slice(0, 500));
  };
  page.on("pageerror", (error) => recordDiagnostic(`pageerror: ${error.message}`));
  page.on("requestfailed", (request) => {
    const error = request.failure()?.errorText;
    recordDiagnostic(`requestfailed: ${error} ${request.url()}`);
    if (
      error === "net::ERR_NETWORK_CHANGED" &&
      ["document", "script"].includes(request.resourceType()) &&
      new URL(request.url()).origin === new URL(url).origin
    ) {
      networkChanged = true;
    }
  });
  let status = "timeout";
  let report = "";
  try {
    await page.goto(url, { timeout: Math.min(30_000, remaining()) });
    const output = page.locator('output[data-status="pass"], output[data-status="fail"]');
    await output.waitFor({ timeout: remaining() });
    status = await output.getAttribute("data-status", { timeout: remaining() });
    report = await output.textContent({ timeout: remaining() });
  } catch (error) {
    const output = page.locator("output");
    report =
      ((await output.count()) > 0 &&
        (await output.textContent({ timeout: remaining() }).catch(() => ""))) ||
      error.message;
  } finally {
    await page.close();
  }
  return { status, report, diagnostics, networkChanged };
}

export async function runBrowserFixture(browser, url, onRetry, { budgetMs = 60_000 } = {}) {
  const budget = () => {
    const deadline = Date.now() + budgetMs;
    return () => Math.max(1, deadline - Date.now());
  };
  const result = await runAttempt(browser, url, budget());
  if (result.status === "pass" || !result.networkChanged) return result;

  // Chromium aborts in-flight local module loads whenever a host interface changes, which
  // happens each time a Docker network is created or removed. Dispose the interrupted
  // document and replay it once with a full budget: a fixture like stream-test-lifecycle
  // needs most of one budget to mount, so a replay limited to what the interrupted load
  // left over cannot pass.
  onRetry(result);
  return runAttempt(browser, url, budget());
}
