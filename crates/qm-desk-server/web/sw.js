// Quartermaster Desk PWA Service Worker (zero-CDN): W3C Web Push & click-to-focus /desk.

self.addEventListener("install", (event) => {
  event.waitUntil(self.skipWaiting());
});

self.addEventListener("activate", (event) => {
  event.waitUntil(self.clients.claim());
});

self.addEventListener("push", (event) => {
  let data = {
    title: "Quartermaster Desk",
    body: "New update available",
    click_path: "/desk",
    urgency: "normal"
  };
  if (event.data) {
    try {
      const parsed = event.data.json();
      if (parsed && typeof parsed === "object") {
        data = Object.assign(data, parsed);
      }
    } catch (_) {
      try {
        data.body = event.data.text();
      } catch (_) {}
    }
  }

  const options = {
    body: data.body || "",
    icon: "/desk/icon.svg",
    badge: "/desk/icon.svg",
    tag: "qm-desk-notification",
    renotify: true,
    data: {
      click_path: typeof data.click_path === "string" && data.click_path.startsWith("/")
        ? data.click_path
        : "/desk"
    }
  };

  event.waitUntil(self.registration.showNotification(data.title || "Quartermaster Desk", options));
});

self.addEventListener("notificationclick", (event) => {
  event.notification.close();
  const targetPath = (event.notification && event.notification.data && event.notification.data.click_path) || "/desk";
  const targetUrl = new URL(targetPath, self.location.origin).href;

  event.waitUntil(
    self.clients.matchAll({ type: "window", includeUncontrolled: true }).then((clients) => {
      for (const client of clients) {
        if (client.url && client.url.startsWith(self.location.origin + "/desk") && "focus" in client) {
          return client.focus();
        }
      }
      if (self.clients.openWindow) {
        return self.clients.openWindow(targetUrl);
      }
      return undefined;
    })
  );
});
