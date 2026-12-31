// The pages work without this file. It shows that a form is on its way, and
// keeps the values of the page new while somebody looks at it.
"use strict";

const busy = (form, on) => form.toggleAttribute("data-busy", on);
document.addEventListener("submit", (event) => busy(event.target, true));
// The browser can show the old page again when the user goes back.
addEventListener("pageshow", () => document.querySelectorAll("form").forEach((form) => busy(form, false)));

const lost = document.getElementById("lost");

async function refresh() {
  if (!document.hidden) {
    try {
      const answer = await fetch(lost.dataset.from, { signal: AbortSignal.timeout(15000) });
      if (answer.redirected) {
        location.replace(answer.url); // The session ended.
        return;
      }
      if (!answer.ok) throw new Error(answer.statusText);
      const page = new DOMParser().parseFromString(await answer.text(), "text/html");
      for (const part of document.querySelectorAll("[data-live]")) {
        const next = page.getElementById(part.id);
        if (!next) continue; // Another tab deleted what this part shows.
        // Keep troubleshooting open while the certificate is pending.
        if (part.querySelector("details[open]")) next.querySelector("details")?.setAttribute("open", "");
        // A part without a change keeps its focus and its selected text.
        if (part.isEqualNode(next)) continue;
        // A person who is on a button or a link of the part stays on the same
        // one. When the new part does not have it, no other one gets the focus:
        // Enter must not do another thing than the person saw.
        const on = part.contains(document.activeElement) && document.activeElement;
        part.replaceChildren(...next.childNodes);
        if (on) {
          // The attribute: a button with the name "action" hides form.action.
          const to = (control) => control.form?.getAttribute("action");
          const same = (control) => control.isEqualNode(on) && to(control) === to(on);
          [...part.querySelectorAll(on.localName)].find(same)?.focus({ preventScroll: true });
        }
      }
      lost.hidden = true;
    } catch {
      lost.hidden = false;
    }
  }
  setTimeout(refresh, 5000);
}

if (lost) setTimeout(refresh, 5000);
