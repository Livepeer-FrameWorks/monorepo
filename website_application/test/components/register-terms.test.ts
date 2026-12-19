import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/svelte";
import { TERMS_VERSION } from "@frameworks/site-config";
import RegisterPage from "../../src/routes/register/+page.svelte";

const mocks = vi.hoisted(() => ({ post: vi.fn(), goto: vi.fn() }));
vi.mock("$lib/authAPI", () => ({ authAPI: { post: mocks.post } }));
vi.mock("$app/navigation", () => ({ goto: mocks.goto, beforeNavigate: vi.fn() }));

// A Turnstile site key in a local .env would make the form wait for a captcha token.
beforeEach(() => {
  vi.stubEnv("VITE_TURNSTILE_AUTH_SITE_KEY", "");
});

afterEach(() => {
  vi.unstubAllEnvs();
  cleanup();
  mocks.post.mockReset();
  mocks.goto.mockReset();
});

async function fillForm() {
  await fireEvent.input(screen.getByLabelText("Email Address"), {
    target: { value: "new@example.com" },
  });
  await fireEvent.input(screen.getByLabelText("Password"), {
    target: { value: "long-enough-password" },
  });
  await fireEvent.input(screen.getByLabelText("Confirm Password"), {
    target: { value: "long-enough-password" },
  });
}

// The Create Account button sits outside the form and submits it through its
// form attribute, which jsdom does not follow; submit the form it names.
async function submitForm() {
  const button = screen.getByRole("button", { name: "Create Account" });
  const form = document.getElementById(button.getAttribute("form") ?? "");
  if (!form) throw new Error("Create Account names no form");
  await fireEvent.submit(form);
}

describe("register terms acceptance", () => {
  it("links the Terms of Service and Acceptable Use Policy beside the checkbox", () => {
    render(RegisterPage);

    expect(
      screen.getByRole("checkbox", {
        name: "I agree to the Terms of Service and Acceptable Use Policy",
      })
    ).toBeTruthy();
    expect(screen.getByRole("link", { name: "Terms of Service" }).getAttribute("href")).toMatch(
      /\/terms$/
    );
    expect(
      screen.getByRole("link", { name: "Acceptable Use Policy" }).getAttribute("href")
    ).toMatch(/\/aup$/);
  });

  it("refuses to submit until the terms are accepted", async () => {
    render(RegisterPage);
    await fillForm();

    await submitForm();

    expect(
      await screen.findByText(
        "Accept the Terms of Service and Acceptable Use Policy to create an account."
      )
    ).toBeTruthy();
    expect(mocks.post).not.toHaveBeenCalled();
  });

  it("sends the accepted terms version with the registration", async () => {
    mocks.post.mockResolvedValue({ data: { success: true } });
    render(RegisterPage);
    await fillForm();

    await fireEvent.click(
      screen.getByRole("checkbox", {
        name: "I agree to the Terms of Service and Acceptable Use Policy",
      })
    );
    await submitForm();

    await waitFor(() => expect(mocks.post).toHaveBeenCalledTimes(1));
    expect(mocks.post).toHaveBeenCalledWith(
      "/register",
      expect.objectContaining({ email: "new@example.com", terms_version: TERMS_VERSION })
    );
  });
});
