// MailBroker admin: CSRF for fetch calls and the IMAP forms' Test
// connection button.
//
// The admin has no login. Every write needs the page's CSRF token (the
// csrf-token meta tag) and must come from the admin's own origin, which the
// browser proves with its Origin header on fetch and form posts.
"use strict";

const MB = (() => {
  const csrf = () => document.querySelector('meta[name="csrf-token"]')?.content || "";

  // postJSON sends body as JSON with the page's CSRF token.
  async function postJSON(url, body) {
    const r = await fetch(url, {
      method: "POST",
      credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": csrf() },
      body: JSON.stringify(body ?? {}),
    });
    let data = {};
    try { data = await r.json(); } catch (_) { /* not JSON */ }
    if (!r.ok) throw new Error(data.error || r.statusText);
    return data;
  }

  // "Test connection" on the Add account and Switch to IMAP forms: post the
  // form and show the JSON result in place, so the app password stays in
  // its field (the server never sends it back in a page). Without
  // JavaScript the button posts the form and the page comes back with the
  // result. A form's data-test-hint says what to click next.
  async function imapTest(form, button) {
    if (!form.reportValidity()) return;
    const status = form.querySelector("[data-status]");
    const hint = form.dataset.testHint || "Nothing was saved yet: click Save account.";
    button.disabled = true;
    if (status) { status.textContent = "Testing…"; status.classList.remove("err"); }
    try {
      const r = await fetch(button.formAction, {
        method: "POST",
        credentials: "same-origin",
        headers: { "Accept": "application/json", "X-CSRF-Token": csrf() },
        body: new URLSearchParams(new FormData(form)),
      });
      let data = {};
      try { data = await r.json(); } catch (_) { /* not JSON */ }
      const msg = data.message || data.error || r.statusText;
      if (status) {
        status.textContent = data.ok ? msg + " " + hint : msg;
        status.classList.toggle("err", !data.ok);
      }
    } catch (e) {
      if (status) { status.textContent = e.message; status.classList.add("err"); }
    } finally {
      button.disabled = false;
    }
  }

  document.addEventListener("DOMContentLoaded", () => {
    for (const form of document.querySelectorAll("form[data-imap-form]")) {
      const button = form.querySelector("[data-test-button]");
      button && button.addEventListener("click", e => { e.preventDefault(); imapTest(form, button); });
    }
  });

  return { csrf, postJSON };
})();
