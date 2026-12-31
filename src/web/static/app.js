// The pages work without this file. It shows that a form is on its way, and
// keeps the values of the home page new while somebody looks at it.
"use strict";

const busy = (form, on) => form.toggleAttribute("data-busy", on);
document.addEventListener("submit", (event) => busy(event.target, true));
// The browser can show the old page again when the user goes back.
addEventListener("pageshow", () => document.querySelectorAll("form").forEach((form) => busy(form, false)));

const lost = document.getElementById("lost");

async function refresh() {
  if (!document.hidden) {
    try {
      const answer = await fetch("/", { signal: AbortSignal.timeout(15000) });
      if (answer.redirected) {
        location.replace(answer.url); // The session ended.
        return;
      }
      if (!answer.ok) throw new Error(answer.statusText);
      const page = new DOMParser().parseFromString(await answer.text(), "text/html");
      for (const part of document.querySelectorAll("[data-live]")) {
        const next = page.getElementById(part.id);
        // Keep troubleshooting open while the certificate is pending.
        if (part.querySelector("details[open]")) next.querySelector("details")?.setAttribute("open", "");
        // A part without a change keeps its focus and its selected text.
        if (!part.isEqualNode(next)) part.replaceChildren(...next.childNodes);
      }
      lost.hidden = true;
    } catch {
      lost.hidden = false;
    }
  }
  setTimeout(refresh, 5000);
}

if (lost) setTimeout(refresh, 5000);
