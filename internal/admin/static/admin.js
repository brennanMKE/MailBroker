// MailBroker admin: CSRF for fetch calls and JSON-redirect forms.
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

  // A form with data-json-redirect POSTs its fields as JSON to its action
  // and follows the returned redirect, which may be off-site (e.g. Google's
  // consent page); the CSP's form-action 'self' blocks that for plain forms.
  async function jsonRedirect(form) {
    const status = form.querySelector("[data-status]");
    const button = form.querySelector("button");
    button && (button.disabled = true);
    try {
      const done = await postJSON(form.action, Object.fromEntries(new FormData(form)));
      window.location.assign(done.redirect);
    } catch (e) {
      if (status) { status.textContent = e.message; status.classList.add("err"); }
      button && (button.disabled = false);
    }
  }

  // "Test connection" on the Add account form: post the form and show the
  // JSON result in place, so the app password stays in its field (the
  // server never sends it back in a page). Without JavaScript the button
  // posts the form and the page comes back with the result.
  async function imapTest(form, button) {
    if (!form.reportValidity()) return;
    const status = form.querySelector("[data-status]");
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
        status.textContent = data.ok ? msg + " Nothing was saved yet: click Save account." : msg;
        status.classList.toggle("err", !data.ok);
      }
    } catch (e) {
      if (status) { status.textContent = e.message; status.classList.add("err"); }
    } finally {
      button.disabled = false;
    }
  }

  document.addEventListener("DOMContentLoaded", () => {
    for (const form of document.querySelectorAll("form[data-json-redirect]")) {
      form.addEventListener("submit", e => { e.preventDefault(); jsonRedirect(form); });
    }
    for (const form of document.querySelectorAll("form[data-imap-form]")) {
      const button = form.querySelector("[data-test-button]");
      button && button.addEventListener("click", e => { e.preventDefault(); imapTest(form, button); });
    }
  });

  return { csrf, postJSON };
})();
