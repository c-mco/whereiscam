// "Shout Cam a beer": the invite form on the public page, and the little
// card that waits for Cam's answer. The token for a sent invite lives in
// localStorage so a reload (or the page's own auto-refresh) keeps the card.
(function () {
  "use strict";
  const section = document.querySelector(".invite-section");
  if (!section) return;

  const KEY = "whereiscam.invite";
  const POLL_MS = 20000;
  const openBtn = document.getElementById("invite-open");
  const blurb = document.getElementById("invite-blurb");
  const form = document.getElementById("invite-form");
  // "That's your two shouts this hour": shown in place of the button until
  // the sender gets an invite back. The server renders it on page load; a
  // sender who uses their last invite here learns the time from the reply.
  const limitEl = document.getElementById("invite-limit");
  const limitIn = limitEl && limitEl.querySelector(".invite-limit-in");
  const OUT_KEY = "whereiscam.inviteOutUntil";
  let limitTimer = null;
  const result = document.getElementById("invite-result");
  const resultMsg = result.querySelector(".invite-result-msg");
  const replyEl = result.querySelector(".invite-reply");
  const againBtn = result.querySelector(".invite-again");
  const notifyWrap = result.querySelector(".invite-notify");
  const notifyBtn = notifyWrap && notifyWrap.querySelector(".invite-notify-btn");
  const notifyNote = notifyWrap && notifyWrap.querySelector(".invite-notify-note");
  let pollTimer = null;
  let shownReply = "";

  // A push subscription made only to hear Cam's answer is marked, so the pub
  // alerts code (and the service worker) never quietly sign it up for alerts,
  // and it's dropped once the answer is in.
  const INVITE_ONLY = "whereiscam.inviteOnlyPush";
  const FLAG_CACHE = "whereiscam-flags";
  const FLAG_URL = "/__invite-only-push";

  function saved() {
    try { return JSON.parse(localStorage.getItem(KEY) || "null"); } catch (e) { return null; }
  }
  function save(v) {
    try { v ? localStorage.setItem(KEY, JSON.stringify(v)) : localStorage.removeItem(KEY); } catch (e) { /* private mode */ }
  }

  function showForm(open) {
    if (!form || !openBtn) return;
    form.hidden = !open;
    openBtn.hidden = open;
    if (blurb) blurb.hidden = open;
    openBtn.setAttribute("aria-expanded", String(open));
    if (open) {
      const first = form.querySelector("input[name=name]");
      if (first) first.focus();
    }
  }

  function pushSupported() {
    return "serviceWorker" in navigator && "PushManager" in window && "Notification" in window;
  }

  // state: "offer", "on", "blocked" or "" (hide it)
  function showNotify(state, note) {
    if (!notifyWrap) return;
    if (state === "offer" && (!pushSupported() || Notification.permission === "denied")) {
      state = pushSupported() ? "blocked" : "";
    }
    notifyWrap.hidden = !state;
    notifyBtn.hidden = state !== "offer";
    const text = note || (state === "on" ? "You'll get a notification when he answers."
      : state === "blocked" ? "Notifications are blocked for this site, so keep this page handy." : "");
    notifyNote.textContent = text;
    notifyNote.hidden = !text;
  }

  function markInviteOnly(endpoint) {
    try { localStorage.setItem(INVITE_ONLY, endpoint); } catch (e) { /* private mode */ }
    try { if (window.caches) caches.open(FLAG_CACHE).then((c) => c.put(FLAG_URL, new Response(endpoint))); } catch (e) { /* no cache storage */ }
  }

  async function dropInviteOnly() {
    let endpoint = null;
    try { endpoint = localStorage.getItem(INVITE_ONLY); localStorage.removeItem(INVITE_ONLY); } catch (e) { /* private mode */ }
    try { if (window.caches) await caches.delete(FLAG_CACHE); } catch (e) { /* no cache storage */ }
    if (!endpoint || !("serviceWorker" in navigator)) return;
    try {
      const reg = await navigator.serviceWorker.getRegistration();
      const sub = reg && reg.pushManager && await reg.pushManager.getSubscription();
      if (sub && sub.endpoint === endpoint) await sub.unsubscribe();
    } catch (e) { /* nothing to tidy */ }
  }

  function serverKey(b64) {
    const padded = b64 + "=".repeat((4 - (b64.length % 4)) % 4);
    const raw = atob(padded.replace(/-/g, "+").replace(/_/g, "/"));
    return Uint8Array.from(raw, (c) => c.charCodeAt(0));
  }

  async function turnOnNotify() {
    const s = saved();
    if (!s || !s.token || !pushSupported()) return;
    notifyBtn.disabled = true;
    notifyBtn.textContent = "Turning on...";
    let fresh = null;
    try {
      const permission = await Notification.requestPermission();
      if (permission !== "granted") {
        showNotify(permission === "denied" ? "blocked" : "offer");
        return;
      }
      await navigator.serviceWorker.register("/sw.js");
      const reg = await navigator.serviceWorker.ready;
      let sub = await reg.pushManager.getSubscription();
      if (!sub) {
        const keyRes = await fetch("/api/push/vapid-public-key");
        const keyData = await keyRes.json();
        if (!keyData.public_key) throw new Error("no server key");
        sub = await reg.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey: serverKey(keyData.public_key) });
        fresh = sub.endpoint;
        markInviteOnly(fresh);
      }
      const json = sub.toJSON();
      const res = await fetch("/api/invite/" + encodeURIComponent(s.token) + "/notify", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ endpoint: json.endpoint, keys: { p256dh: json.keys.p256dh, auth: json.keys.auth } }),
      });
      const data = await res.json().catch(() => ({}));
      if (res.ok && data.success) {
        showNotify("on");
        return;
      }
      if (fresh) await dropInviteOnly();
      if (res.status === 409) { checkReply(); return; }
      showNotify("offer", data.error || "That didn't work. Keep this page handy instead.");
    } catch (e) {
      if (fresh) await dropInviteOnly();
      showNotify("offer", "Your browser wouldn't turn notifications on. Keep this page handy instead.");
    } finally {
      notifyBtn.disabled = false;
      notifyBtn.textContent = "Notify me when he answers";
    }
  }

  function showResult(msg, reply) {
    result.hidden = false;
    resultMsg.textContent = msg;
    replyEl.hidden = !reply;
    replyEl.textContent = reply || "";
    againBtn.hidden = !reply;
    if (reply) showNotify("");
    if (form) form.hidden = true;
    if (openBtn) openBtn.hidden = true;
    if (blurb) blurb.hidden = true;
    if (limitEl) limitEl.hidden = true;
    if (limitTimer) { clearTimeout(limitTimer); limitTimer = null; }
  }

  function outUntil() {
    let until = limitEl ? Number(limitEl.dataset.until || 0) : 0;
    try { until = Math.max(until, Number(localStorage.getItem(OUT_KEY) || 0)); } catch (e) { /* private mode */ }
    return until;
  }

  // The resting state: the invite button, or the out-of-shouts line while the
  // sender waits for an invite back.
  function showStart() {
    if (limitTimer) clearTimeout(limitTimer);
    limitTimer = null;
    const left = outUntil() - Date.now();
    const out = !!limitEl && left > 0;
    if (limitEl) limitEl.hidden = !out;
    if (openBtn) openBtn.hidden = out;
    if (blurb) blurb.hidden = out;
    if (out) {
      const mins = Math.ceil(left / 60000);
      if (limitIn) limitIn.textContent = mins <= 1 ? "a minute" : mins + " minutes";
      limitTimer = setTimeout(showStart, Math.min(left, 60000) + 500);
    } else {
      try { localStorage.removeItem(OUT_KEY); } catch (e) { /* private mode */ }
    }
  }

  function resetAll() {
    stopPolling();
    shownReply = "";
    save(null);
    showNotify("");
    dropInviteOnly();
    result.hidden = true;
    if (form) { form.reset(); syncElsewhere(); }
    showStart();
  }

  function stopPolling() {
    if (pollTimer) clearInterval(pollTimer);
    pollTimer = null;
  }

  async function checkReply() {
    const s = saved();
    if (!s || !s.token) return;
    if (document.visibilityState === "hidden") return;
    try {
      const res = await fetch("/api/invite/" + encodeURIComponent(s.token), { cache: "no-store" });
      if (res.status === 404) { resetAll(); return; }
      const data = await res.json();
      if (data.done) {
        // What the card says has stopped being true: he's turned up where he
        // said he was heading, left the pub he asked them to, or the night's
        // over. Drop it and go back to the start.
        resetAll();
      } else if (data.status === "replied") {
        // Keep checking: the answer can still go stale (he leaves the pub).
        const shown = data.replied_at + "|" + data.reply_text;
        if (shownReply !== shown) {
          shownReply = shown;
          showResult("Cam answered at " + data.replied_at + ":", data.reply_text);
          dropInviteOnly();
        }
      } else if (!notifyBtn || !notifyBtn.disabled) {
        showNotify(data.notify ? "on" : "offer");
      }
    } catch (e) { /* try again next tick */ }
  }

  function startPolling() {
    stopPolling();
    checkReply();
    pollTimer = setInterval(checkReply, POLL_MS);
  }

  function syncElsewhere() {
    if (!form) return;
    const select = form.elements.pub;
    const wrap = form.querySelector(".invite-elsewhere");
    const other = select.value === "elsewhere";
    wrap.hidden = !other;
    form.elements.elsewhere.required = other;
  }

  function showError(msg) {
    const el = form.querySelector(".invite-error");
    el.textContent = msg;
    el.hidden = !msg;
  }

  async function submit(e) {
    e.preventDefault();
    showError("");
    const f = form.elements;
    if (!f.name.value.trim()) { showError("Tell Cam who's shouting."); f.name.focus(); return; }
    if (f.pub.value === "elsewhere" && !f.elsewhere.value.trim()) { showError("Which pub?"); f.elsewhere.focus(); return; }

    const btn = form.querySelector(".btn-invite-send");
    btn.disabled = true;
    btn.textContent = "Sending...";
    const body = {
      name: f.name.value,
      pub: f.pub.value,
      elsewhere: f.elsewhere.value,
      when: form.querySelector("input[name=when]:checked").value,
      note: f.note.value,
      website: f.website.value,
    };

    try {
      const res = await fetch("/api/invite", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(body),
      });
      const data = await res.json().catch(() => ({}));
      if (!res.ok || !data.success) {
        showError(data.error || "That didn't send. Try again in a minute.");
        return;
      }
      const backAt = data.shouts_back_at ? Date.parse(data.shouts_back_at) : 0;
      if (backAt) { try { localStorage.setItem(OUT_KEY, String(backAt)); } catch (e2) { /* private mode */ } }
      const waiting = " His answer will show up right here.";
      if (data.token) {
        save({ token: data.token, msg: data.message + waiting });
        showResult(data.message + waiting, "");
        showNotify("offer");
        startPolling();
      } else {
        showResult(data.message, "");
      }
    } catch (err) {
      showError("That didn't send. Check your connection and try again.");
    } finally {
      btn.disabled = false;
      btn.textContent = "Send the invite";
    }
  }

  if (openBtn) openBtn.addEventListener("click", () => showForm(true));
  if (form) {
    form.addEventListener("submit", submit);
    form.elements.pub.addEventListener("change", syncElsewhere);
    syncElsewhere();
  }
  againBtn.addEventListener("click", resetAll);
  if (notifyBtn) notifyBtn.addEventListener("click", turnOnNotify);
  document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") checkReply(); });

  // A fresh page load knows this sender's invites left better than an
  // earlier visit's note does (they may have moved off the home wifi).
  if (limitEl && !limitEl.dataset.until) {
    try { localStorage.removeItem(OUT_KEY); } catch (e) { /* private mode */ }
  }

  const s = saved();
  if (s && s.token) {
    showResult(s.msg || "Invite sent. Waiting on Cam...", "");
    startPolling();
  } else {
    showStart();
  }
})();
