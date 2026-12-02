// MailBroker admin: passkey ceremonies and CSRF for fetch calls.
//
// A form with data-passkey="register" or "login" runs a WebAuthn ceremony:
// it POSTs its fields as JSON to data-begin, passes the returned options to
// navigator.credentials, POSTs the result to data-finish and follows the
// returned redirect. Messages go to the form's [data-status] element.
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

  const b64urlToBuf = s => {
    const b = atob(s.replace(/-/g, "+").replace(/_/g, "/") + "===".slice((s.length + 3) % 4));
    return Uint8Array.from(b, c => c.charCodeAt(0)).buffer;
  };
  const bufToB64url = buf => {
    let s = "";
    for (const b of new Uint8Array(buf)) s += String.fromCharCode(b);
    return btoa(s).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  };

  function creationOptions(o) {
    const pk = { ...o.publicKey };
    pk.challenge = b64urlToBuf(pk.challenge);
    pk.user = { ...pk.user, id: b64urlToBuf(pk.user.id) };
    pk.excludeCredentials = (pk.excludeCredentials || []).map(c => ({ ...c, id: b64urlToBuf(c.id) }));
    return { publicKey: pk };
  }

  function requestOptions(o) {
    const pk = { ...o.publicKey };
    pk.challenge = b64urlToBuf(pk.challenge);
    pk.allowCredentials = (pk.allowCredentials || []).map(c => ({ ...c, id: b64urlToBuf(c.id) }));
    return { publicKey: pk };
  }

  function credentialJSON(cred) {
    const r = cred.response;
    const out = {
      id: cred.id,
      rawId: bufToB64url(cred.rawId),
      type: cred.type,
      authenticatorAttachment: cred.authenticatorAttachment || undefined,
      clientExtensionResults: cred.getClientExtensionResults ? cred.getClientExtensionResults() : {},
      response: { clientDataJSON: bufToB64url(r.clientDataJSON) },
    };
    if (r.attestationObject) {
      out.response.attestationObject = bufToB64url(r.attestationObject);
      if (r.getTransports) out.response.transports = r.getTransports();
    } else {
      out.response.authenticatorData = bufToB64url(r.authenticatorData);
      out.response.signature = bufToB64url(r.signature);
      if (r.userHandle) out.response.userHandle = bufToB64url(r.userHandle);
    }
    return out;
  }

  async function ceremony(form) {
    const status = form.querySelector("[data-status]");
    const button = form.querySelector("button");
    const say = (msg, err) => { if (status) { status.textContent = msg; status.classList.toggle("err", !!err); } };
    if (!window.PublicKeyCredential) { say("This browser doesn't support passkeys.", true); return; }
    button && (button.disabled = true);
    try {
      const fields = Object.fromEntries(new FormData(form));
      say("Waiting for your passkey…");
      const opts = await postJSON(form.dataset.begin, fields);
      const cred = form.dataset.passkey === "login"
        ? await navigator.credentials.get(requestOptions(opts))
        : await navigator.credentials.create(creationOptions(opts));
      const done = await postJSON(form.dataset.finish, credentialJSON(cred));
      say("Done.");
      window.location.assign(done.redirect || "/admin/");
    } catch (e) {
      say(e.name === "NotAllowedError" ? "Cancelled or timed out. Try again." : e.message, true);
    } finally {
      button && (button.disabled = false);
    }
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

  document.addEventListener("DOMContentLoaded", () => {
    for (const form of document.querySelectorAll("form[data-passkey]")) {
      form.addEventListener("submit", e => { e.preventDefault(); ceremony(form); });
    }
    for (const form of document.querySelectorAll("form[data-json-redirect]")) {
      form.addEventListener("submit", e => { e.preventDefault(); jsonRedirect(form); });
    }
  });

  return { csrf, postJSON };
})();
