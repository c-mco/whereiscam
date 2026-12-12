// whereis.cam Service Worker for PWA and Web Push
// Bump CACHE_NAME whenever caching behaviour changes so old caches are purged.
const CACHE_NAME = 'whereiscam-v3';
// Only what the pages actually load. The icons are inlined in the HTML.
const ASSETS_TO_CACHE = [
  '/static/fonts/calistoga-latin.woff2',
  '/static/fonts/josefinsans-latin.woff2',
  '/static/favicon.svg'
];

self.addEventListener('install', (event) => {
  self.skipWaiting();
  event.waitUntil(
    caches.open(CACHE_NAME).then((cache) => cache.addAll(ASSETS_TO_CACHE))
  );
});

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys().then((keys) => {
      return Promise.all(
        keys.filter((key) => key !== CACHE_NAME).map((key) => caches.delete(key))
      );
    }).then(() => self.clients.claim())
  );
});

// Versioned URLs (?v=<content hash>) and fonts never change in place, so
// serve them from the cache without a network round trip.
function isImmutable(url) {
  return url.searchParams.has('v') || url.pathname.startsWith('/static/fonts/');
}

self.addEventListener('fetch', (event) => {
  if (event.request.method !== 'GET') {
    return;
  }
  const url = new URL(event.request.url);
  if (url.origin !== self.location.origin || url.pathname.startsWith('/api/') || event.request.mode === 'navigate') {
    return;
  }

  if (isImmutable(url)) {
    event.respondWith(
      caches.match(event.request).then((cached) => cached || fetch(event.request).then((response) => {
        if (response.ok) {
          const copy = response.clone();
          caches.open(CACHE_NAME).then(async (cache) => {
            // Drop older versions of the same file so the cache doesn't grow
            // with every deploy.
            for (const key of await cache.keys()) {
              const old = new URL(key.url);
              if (old.pathname === url.pathname && old.search !== url.search) await cache.delete(key);
            }
            await cache.put(event.request, copy);
          });
        }
        return response;
      }))
    );
    return;
  }

  // Everything else: network-first so deployed changes reach returning
  // visitors; the cache is only an offline fallback.
  // cache: 'no-cache' revalidates with the server (cheap 304s via ETag) rather
  // than trusting the long max-age older server versions handed out.
  event.respondWith(
    fetch(event.request, { cache: 'no-cache' }).then((response) => {
      if (response.ok) {
        const copy = response.clone();
        caches.open(CACHE_NAME).then((cache) => cache.put(event.request, copy));
      }
      return response;
    }).catch(() => caches.match(event.request))
  );
});

// Push Notification Event Listener
self.addEventListener('push', (event) => {
  let data = {};
  if (event.data) {
    try {
      data = event.data.json();
    } catch (e) {
      data = { title: event.data.text() };
    }
  }

  const title = data.title || "★ Cam is at the pub!";
  const options = {
    body: data.body || "Pints are flowing. Pull up a stool and say g'day!",
    icon: data.icon || "/static/favicon.svg",
    badge: data.badge || "/static/favicon.svg",
    vibrate: [200, 100, 200],
    data: { url: data.url || "/" }
  };

  event.waitUntil(self.registration.showNotification(title, options));
});

// Browsers sometimes replace a push subscription (expiry, key rotation).
// Without this the server keeps the dead endpoint and the device quietly
// stops getting alerts while the page still says notifications are on.
self.addEventListener('pushsubscriptionchange', (event) => {
  event.waitUntil((async () => {
    const oldSub = event.oldSubscription;
    let newSub = event.newSubscription;
    // A subscription made only to hear back about one beer invite isn't an
    // alerts signup, so don't turn its replacement into one.
    try {
      const flags = await caches.open('whereiscam-flags');
      const marked = await flags.match('/__invite-only-push');
      if (marked && (!oldSub || (await marked.text()) === oldSub.endpoint)) return;
    } catch (e) { /* no cache storage: carry on as before */ }
    if (!newSub) {
      const res = await fetch('/api/push/vapid-public-key');
      const data = await res.json();
      if (!data.public_key) return;
      const padding = '='.repeat((4 - (data.public_key.length % 4)) % 4);
      const raw = atob((data.public_key + padding).replace(/-/g, '+').replace(/_/g, '/'));
      const key = Uint8Array.from(raw, (c) => c.charCodeAt(0));
      newSub = await self.registration.pushManager.subscribe({
        userVisibleOnly: true,
        applicationServerKey: key
      });
    }
    const json = newSub.toJSON();
    await fetch('/api/push/subscribe', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ endpoint: json.endpoint, keys: { p256dh: json.keys.p256dh, auth: json.keys.auth } })
    });
    if (oldSub && oldSub.endpoint && oldSub.endpoint !== json.endpoint) {
      await fetch('/api/push/unsubscribe', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ endpoint: oldSub.endpoint })
      });
    }
  })());
});

// Notification Click Event Listener
self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const targetUrl = (event.notification.data && event.notification.data.url) || "/";

  event.waitUntil(
    clients.matchAll({ type: 'window', includeUncontrolled: true }).then((windowClients) => {
      for (let client of windowClients) {
        if (client.url === targetUrl && 'focus' in client) {
          return client.focus();
        }
      }
      if (clients.openWindow) {
        return clients.openWindow(targetUrl);
      }
    })
  );
});
