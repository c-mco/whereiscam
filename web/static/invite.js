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
  const form = document.getElementById("invite-form");
  const result = document.getElementById("invite-result");
  const resultMsg = result.querySelector(".invite-result-msg");
  const replyEl = result.querySelector(".invite-reply");
  const againBtn = result.querySelector(".invite-again");
  let pollTimer = null;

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
    openBtn.setAttribute("aria-expanded", String(open));
    if (open) {
      const first = form.querySelector("input[name=name]");
      if (first) first.focus();
    }
  }

  function showResult(msg, reply) {
    result.hidden = false;
    resultMsg.textContent = msg;
    replyEl.hidden = !reply;
    replyEl.textContent = reply || "";
    againBtn.hidden = !reply;
    if (form) form.hidden = true;
    if (openBtn) openBtn.hidden = true;
  }

  function resetAll() {
    stopPolling();
    save(null);
    result.hidden = true;
    if (openBtn) openBtn.hidden = false;
    if (form) { form.reset(); syncElsewhere(); }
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
      if (data.status === "replied") {
        stopPolling();
        showResult("Cam answered at " + data.replied_at + ":", data.reply_text);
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

  async function currentPushSubscription() {
    try {
      if (!("serviceWorker" in navigator)) return null;
      const reg = await navigator.serviceWorker.getRegistration();
      if (!reg || !reg.pushManager) return null;
      const sub = await reg.pushManager.getSubscription();
      return sub ? sub.toJSON() : null;
    } catch (e) { return null; }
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
    const push = await currentPushSubscription();
    if (push && push.endpoint && push.keys) body.push = { endpoint: push.endpoint, keys: push.keys };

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
      const waiting = push ? " You'll see his answer here, and get a notification." : " Keep this page handy to see his answer.";
      if (data.token) {
        save({ token: data.token, msg: data.message + waiting });
        showResult(data.message + waiting, "");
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
  document.addEventListener("visibilitychange", () => { if (document.visibilityState === "visible") checkReply(); });

  const s = saved();
  if (s && s.token) {
    showResult(s.msg || "Invite sent. Waiting on Cam...", "");
    startPolling();
  }
})();
