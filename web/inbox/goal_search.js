// Never navigate to a pasted URL. Strip incidental query/fragment data from
// task links before GET submission. Go checks the actual bound Desk origins.
(() => {
  for (const form of document.querySelectorAll('form[data-activity-find]')) {
    const input = form.elements.namedItem('q');
    input.addEventListener('input', () => input.setCustomValidity(''));
    form.addEventListener('submit', event => {
      const raw = input.value.trim();
      if (!raw.startsWith('/') && !raw.includes('://') && !raw.includes('/tap/')) return;
      try {
        const u = new URL(raw,location.origin);
        if (!['https:','http:'].includes(u.protocol) || u.username || u.password || raw.startsWith('//') || !/^\/desk\/tasks\/[A-Za-z0-9][A-Za-z0-9._-]*$/.test(u.pathname)) throw Error();
        const clean = raw.split(/[?#]/, 1)[0];
        if (!/^(?:https?:\/\/[^/?#]+)?\/desk\/tasks\/[A-Za-z0-9][A-Za-z0-9._-]*$/i.test(clean)) throw Error();
        input.value = clean; // keep absolute origins for the server's own allowlist
      } catch {
        event.preventDefault();
        input.setCustomValidity('Use a task ID, visible label, or a local Desk task link.');
        input.reportValidity();
      }
    });
  }
})();
