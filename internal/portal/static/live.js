// Shows news on the page of an app or an operation. Without this script, the page is as complete,
// and somebody loads it again to see what is new.
//
// Every part of the page that can change is marked with data-part. The one with the state is
// called "live", and its data-every says how many seconds to wait. The portal leaves that out as
// soon as nothing can change any more.
"use strict";

// The list of tenants closes as soon as somebody goes on elsewhere.
for (const list of document.querySelectorAll("header details")) {
  const leave = (event) => { if (!list.contains(event.target)) list.open = false; };
  document.addEventListener("click", leave);
  document.addEventListener("focusin", leave);
  list.addEventListener("keydown", (event) => {
    if (event.key !== "Escape" || !list.open) return;
    list.open = false;
    list.querySelector("summary").focus();
  });
}

(() => {
  const live = () => document.querySelector('[data-part="live"]');
  if (!live() || !live().dataset.every) return;

  // The new content comes without a word, so only this line speaks, and only if the state is another one.
  const line = document.createElement("div"), said = document.createElement("span"), button = document.createElement("button");
  line.className = "news";
  said.setAttribute("role", "status");
  button.type = "button";
  line.append(said, button);
  live().after(line);

  let running = true, timer;
  const say = (text) => { if (said.textContent !== text) said.textContent = text; };
  const state = () => [...live().querySelectorAll(".state, .lead")].map((e) => e.textContent.trim()).filter(Boolean).join(" – ");
  const name = () => {
    button.textContent = running ? "Stop looking for news" : "Look for news again";
    say(running ? "This page looks for news by itself." : "This page no longer looks for news.");
  };

  // Whoever is writing something must not lose it.
  const writing = (part) => [...part.querySelectorAll("input:not([type=hidden]), textarea")]
    .some((field) => field === document.activeElement || field.value !== field.defaultValue);
  const renew = (page) => {
    for (const old of document.querySelectorAll("[data-part]")) {
      const fresh = page.querySelector(`[data-part="${old.dataset.part}"]`);
      if (!fresh || old.isEqualNode(fresh) || writing(old)) continue;
      const at = old.contains(document.activeElement) ? document.activeElement : null, copy = document.importNode(fresh, true);
      old.replaceWith(copy);
      // The focus stays on the same link or table, or the keyboard would begin at the top again.
      const same = at && [...copy.querySelectorAll(at.tagName)].find((e) => ["href", "aria-label"].every((a) => e.getAttribute(a) === at.getAttribute(a)));
      if (same) same.focus({ preventScroll: true });
    }
  };

  const look = async () => {
    let next = null;
    try {
      const answer = await fetch(location.href, { headers: { "Sanad-Look": "1" }, redirect: "manual" });
      if (answer.type === "opaqueredirect") {
        say("Your session has ended. Load this page again to sign in.");
        button.remove();
        return;
      }
      if (answer.status === 404) { // for example, somebody took the role away
        location.reload();
        return;
      }
      if (answer.ok) next = new DOMParser().parseFromString(await answer.text(), "text/html");
    } catch { /* the portal is away */ }
    if (!running) return;
    if (!next?.querySelector('[data-part="live"]')) {
      say("No news can be read at the moment, so this page can be old. It keeps trying.");
    } else {
      const before = state();
      renew(next);
      if (state() !== before) say("New: " + state());
      else if (!said.textContent.startsWith("New: ")) name();
      if (!live().dataset.every) {
        button.remove();
        return;
      }
    }
    wait();
  };
  const wait = () => {
    clearTimeout(timer);
    timer = setTimeout(() => (document.hidden ? wait() : look()), 1000 * (live().dataset.every || 5));
  };
  button.addEventListener("click", () => {
    running = !running;
    name();
    if (running) look(); else clearTimeout(timer);
  });
  name();
  wait();
})();
