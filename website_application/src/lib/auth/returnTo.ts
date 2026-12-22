export function safeReturnTo(value: string | null, loginPath: string): string | null {
  if (!value || !value.startsWith("/")) return null;
  // Browsers read a backslash as a slash and drop tabs and newlines, so the
  // parsed URL decides whether the target stays on this origin.
  const origin = "https://return-to.invalid";
  if (!URL.canParse(value, origin) || new URL(value, origin).origin !== origin) return null;
  if (value === loginPath || value.startsWith(`${loginPath}?`)) return null;
  return value;
}
