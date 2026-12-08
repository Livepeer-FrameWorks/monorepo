// Small DOM builders shared by the network explorer and its Livepeer panel. Response data always reaches the page
// through textContent; only the static icon paths below are markup.
export function node<K extends keyof HTMLElementTagNameMap>(
  name: K,
  text?: string,
  className?: string
): HTMLElementTagNameMap[K] {
  const element = document.createElement(name);
  if (text !== undefined) element.textContent = text;
  if (className) element.className = className;
  return element;
}
export function button(label: string, action: () => void, className = "") {
  const result = node("button", label, className);
  result.type = "button";
  result.onclick = () => action();
  return result;
}
export const icons = {
  refresh:
    '<path d="M20 7v5h-5M4 17v-5h5"/><path d="M6 7a7 7 0 0 1 12-1l2 3M4 15l2 3a7 7 0 0 0 12-1"/>',
  reset: '<path d="m3 10 9-7 9 7v10H3Z"/><path d="M9 20v-7h6v7"/>',
  expand: '<path d="M8 3H3v5m13-5h5v5M3 16v5h5m13-5v5h-5"/>',
  close: '<path d="m6 6 12 12M6 18 18 6"/>',
};
export function iconButton(label: string, icon: keyof typeof icons, action: () => void) {
  const result = button("", action, "map-icon-button");
  result.setAttribute("aria-label", label);
  result.title = label;
  result.innerHTML = `<svg viewBox="0 0 24 24" width="18" height="18" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">${icons[icon]}</svg>`;
  return result;
}
export function select(label: string, entries: Array<[string, string]>) {
  const wrapper = node("label", undefined, "map-filter");
  const input = node("select");
  input.setAttribute("aria-label", label);
  for (const [value, title] of entries) {
    const option = node("option", title);
    option.value = value;
    input.append(option);
  }
  wrapper.append(node("span", label, "filter-label"), input);
  return { wrapper, input };
}
export function disclosure(label: string, className = "") {
  const element = node("details", undefined, className);
  element.append(node("summary", label));
  return element;
}
export function facts(entries: Array<[string, string]>, className = "map-facts") {
  const list = node("dl", undefined, className);
  for (const [label, value] of entries) {
    const row = node("div");
    row.append(node("dt", label), node("dd", value));
    list.append(row);
  }
  return list;
}
