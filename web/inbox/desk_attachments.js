(() => {
  'use strict';

  const MAX_IMAGES_PER_MESSAGE = 4;
  const MAX_IMAGE_BYTES = 5 * 1024 * 1024; // 5 MiB
  const ALLOWED_MIME_TYPES = Object.freeze([
    'image/png',
    'image/jpeg',
    'image/webp',
    'image/gif',
  ]);
  const ALLOWED_MIME_SET = new Set(ALLOWED_MIME_TYPES);
  const SAFE_ATTACHMENT_ID_RE = /^[a-zA-Z0-9_-]{16,64}$/;
  const ALLOWED_EXT_TO_MIME = Object.freeze({
    '.png': 'image/png',
    '.jpg': 'image/jpeg',
    '.jpeg': 'image/jpeg',
    '.webp': 'image/webp',
    '.gif': 'image/gif',
  });
  const BANNED_EXT_RE = /\.(?:svgz?|xhtml|html?|mjs|cjs|js)$/i;

  const isAllowedMimeType = (mime) => {
    if (typeof mime !== 'string') return false;
    const base = mime.split(';')[0].trim().toLowerCase();
    return ALLOWED_MIME_SET.has(base);
  };

  const isSafeAttachmentId = (id) =>
    typeof id === 'string' && SAFE_ATTACHMENT_ID_RE.test(id);

  const attachmentURL = (id) =>
    isSafeAttachmentId(id) ? `/desk/attachments/${id}` : '';

  const formatByteSize = (bytes) => {
    const n = Number(bytes) || 0;
    if (n < 1024) return `${n} B`;
    if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
    return `${(n / (1024 * 1024)).toFixed(1)} MB`;
  };

  const formatDimensions = (w, h) => {
    const wn = Number(w) || 0;
    const hn = Number(h) || 0;
    return wn > 0 && hn > 0 ? `${wn}×${hn}` : '';
  };

  const extFromName = (name) => {
    if (typeof name !== 'string') return '';
    const idx = name.lastIndexOf('.');
    return idx >= 0 ? name.slice(idx).toLowerCase() : '';
  };

  const defaultNameForMime = (mime) => {
    switch (mime) {
      case 'image/jpeg':
        return 'image.jpg';
      case 'image/webp':
        return 'image.webp';
      case 'image/gif':
        return 'image.gif';
      default:
        return 'image.png';
    }
  };

  const sanitizeDisplayName = (name, mime) => {
    const raw = typeof name === 'string' ? name.trim() : '';
    const base = raw ? raw.replace(/\\/g, '/').split('/').pop() || '' : '';
    const cleaned = base.replace(/[\u0000-\u001f\u007f"'<>`]/g, '').trim();
    if (!cleaned) return defaultNameForMime(mime);
    return cleaned.length > 120 ? cleaned.slice(0, 120) : cleaned;
  };

  const validateClientImageFile = (file) => {
    if (!file || typeof file !== 'object') {
      return { ok: false, error: 'Invalid image file.' };
    }
    const rawType = typeof file.type === 'string' ? file.type.split(';')[0].trim().toLowerCase() : '';
    const rawName = typeof file.name === 'string' ? file.name.trim() : '';

    if (
      rawType === 'image/svg+xml' ||
      rawType === 'text/html' ||
      rawType === 'application/xhtml+xml' ||
      rawType === 'text/javascript' ||
      rawType === 'application/javascript' ||
      BANNED_EXT_RE.test(rawName)
    ) {
      return {
        ok: false,
        error: `${rawName || 'File'} rejected: SVG/HTML/script files are not allowed (PNG, JPEG, WebP, or GIF only).`,
      };
    }

    let resolvedMime = rawType;
    if (resolvedMime) {
      if (!ALLOWED_MIME_SET.has(resolvedMime)) {
        return {
          ok: false,
          error: `${rawName || 'File'} rejected: unsupported type "${resolvedMime}" (PNG, JPEG, WebP, or GIF only).`,
        };
      }
    } else {
      const byExt = ALLOWED_EXT_TO_MIME[extFromName(rawName)];
      if (!byExt) {
        return {
          ok: false,
          error: `${rawName || 'File'} rejected: only PNG, JPEG, WebP, and GIF images are supported.`,
        };
      }
      resolvedMime = byExt;
    }

    const size = Number(file.size);
    if (!Number.isFinite(size) || size <= 0) {
      return {
        ok: false,
        error: `${rawName || 'Image'} rejected: file is empty.`,
      };
    }
    if (size > MAX_IMAGE_BYTES) {
      return {
        ok: false,
        error: `${rawName || 'Image'} rejected: exceeds 5 MiB limit (${formatByteSize(size)}).`,
      };
    }

    return {
      ok: true,
      mimeType: resolvedMime,
      bytes: size,
      name: sanitizeDisplayName(rawName, resolvedMime),
    };
  };

  const isCandidateClipboardFile = (file) => {
    if (!file || typeof file !== 'object') return false;
    const t = typeof file.type === 'string' ? file.type.split(';')[0].trim().toLowerCase() : '';
    const name = typeof file.name === 'string' ? file.name.trim() : '';
    if (t.startsWith('image/')) return true;
    if (ALLOWED_EXT_TO_MIME[extFromName(name)] || BANNED_EXT_RE.test(name)) return true;
    return false;
  };

  const extractImageFilesFromClipboard = (clipboardData) => {
    if (!clipboardData) return [];
    const out = [];
    const items = clipboardData.items;
    if (items && typeof items.length === 'number') {
      for (let i = 0; i < items.length; i += 1) {
        const item = items[i];
        if (!item || item.kind !== 'file' || typeof item.getAsFile !== 'function') continue;
        const file = item.getAsFile();
        if (file && isCandidateClipboardFile(file)) {
          out.push(file);
        }
      }
    }
    if (out.length === 0 && clipboardData.files && typeof clipboardData.files.length === 'number') {
      for (let i = 0; i < clipboardData.files.length; i += 1) {
        const file = clipboardData.files[i];
        if (file && isCandidateClipboardFile(file)) {
          out.push(file);
        }
      }
    }
    return out;
  };

  const extractFilesFromDataTransfer = (dataTransfer) => {
    if (!dataTransfer) return [];
    const out = [];
    if (dataTransfer.files && typeof dataTransfer.files.length === 'number' && dataTransfer.files.length > 0) {
      for (let i = 0; i < dataTransfer.files.length; i += 1) {
        if (dataTransfer.files[i]) out.push(dataTransfer.files[i]);
      }
      return out;
    }
    if (dataTransfer.items && typeof dataTransfer.items.length === 'number') {
      for (let i = 0; i < dataTransfer.items.length; i += 1) {
        const item = dataTransfer.items[i];
        if (item && item.kind === 'file' && typeof item.getAsFile === 'function') {
          const file = item.getAsFile();
          if (file) out.push(file);
        }
      }
    }
    return out;
  };

  const dataTransferHasFiles = (dataTransfer) => {
    if (!dataTransfer) return false;
    if (dataTransfer.files && dataTransfer.files.length > 0) return true;
    const types = dataTransfer.types;
    if (types && typeof types.length === 'number') {
      for (let i = 0; i < types.length; i += 1) {
        if (types[i] === 'Files') return true;
      }
    }
    if (typeof types?.includes === 'function' && types.includes('Files')) return true;
    return false;
  };

  const clearNodeChildren = (node) => {
    if (!node) return;
    while (node.firstChild) node.removeChild(node.firstChild);
  };

  const makeEl = (doc, tag, cls, text) => {
    const n = doc.createElement(tag);
    if (cls) n.className = cls;
    if (text !== undefined && text !== null) n.textContent = String(text);
    return n;
  };

  const normalizeTimelineAttachments = (raw) => {
    if (!Array.isArray(raw) || raw.length === 0) return [];
    const out = [];
    for (const item of raw) {
      if (!item || typeof item !== 'object') continue;
      if (!isSafeAttachmentId(item.id)) continue;
      const mimeType = typeof item.mime_type === 'string' ? item.mime_type.toLowerCase() : '';
      if (mimeType && !isAllowedMimeType(mimeType)) continue;
      out.push({
        id: item.id,
        mime_type: mimeType || 'image/png',
        bytes: Number(item.bytes) || 0,
        width: Number(item.width) || 0,
        height: Number(item.height) || 0,
        name: sanitizeDisplayName(item.name, mimeType || 'image/png'),
      });
    }
    return out;
  };

  const renderTimelineAttachments = (doc, rawAttachments) => {
    const list = normalizeTimelineAttachments(rawAttachments);
    if (!doc || list.length === 0) return null;

    const wrap = makeEl(doc, 'div', 'msg-attachments');
    wrap.setAttribute('data-msg-attachments', '1');

    for (const att of list) {
      const url = attachmentURL(att.id);
      if (!url) continue;

      const link = makeEl(doc, 'a', 'msg-attach-link');
      link.setAttribute('href', url);
      link.setAttribute('target', '_blank');
      link.setAttribute('rel', 'noopener noreferrer');
      link.setAttribute('data-attachment-id', att.id);

      const dims = formatDimensions(att.width, att.height);
      const sizeStr = att.bytes > 0 ? formatByteSize(att.bytes) : '';
      const metaParts = [att.name];
      if (dims) metaParts.push(dims);
      if (sizeStr) metaParts.push(sizeStr);
      link.setAttribute('title', `Open ${metaParts.join(' · ')} in new tab`);

      const img = makeEl(doc, 'img', 'msg-attach-thumb');
      img.setAttribute('src', url);
      img.setAttribute('alt', att.name);
      img.setAttribute('loading', 'lazy');
      img.setAttribute('decoding', 'async');
      link.appendChild(img);

      const cap = makeEl(doc, 'span', 'msg-attach-caption');
      const capParts = [att.name];
      if (sizeStr) capParts.push(sizeStr);
      cap.textContent = capParts.join(' · ');
      link.appendChild(cap);

      wrap.appendChild(link);
    }

    return wrap.childNodes.length > 0 ? wrap : null;
  };

  const createAttachmentsController = (opts = {}) => {
    const doc = opts.document || (typeof document !== 'undefined' ? document : null);
    const win = opts.window || (typeof window !== 'undefined' ? window : globalThis);
    const urlApi = opts.URL || win?.URL || globalThis.URL || null;
    const fetchFn = opts.fetch || (typeof fetch === 'function' ? (...args) => fetch(...args) : null);
    const FormDataCtor = opts.FormData || win?.FormData || globalThis.FormData || null;
    const previewEl = opts.previewEl || null;
    const formEl = opts.formEl || null;
    const fileInputEl = opts.fileInputEl || null;
    const attachBtnEl = opts.attachBtnEl || null;
    const textInputEl = opts.textInputEl || null;
    const onChange = typeof opts.onChange === 'function' ? opts.onChange : () => {};
    const onNotice = typeof opts.onNotice === 'function' ? opts.onNotice : () => {};
    const onUnauthorized = typeof opts.onUnauthorized === 'function' ? opts.onUnauthorized : () => {};

    let pending = [];
    let removeButtons = [];
    let localSeq = 0;
    const instanceToken = Math.random().toString(36).slice(2, 10) || 'att';
    let dragDepth = 0;
    let enabled = true;
    let uploading = false;

    const isLocked = () => !enabled || uploading;

    const revokeItemUrl = (item) => {
      if (item && item.objectUrl && urlApi && typeof urlApi.revokeObjectURL === 'function') {
        try {
          urlApi.revokeObjectURL(item.objectUrl);
        } catch {
          // Ignore invalid/already-revoked object URLs.
        }
        item.objectUrl = '';
      }
    };

    const syncButtonState = () => {
      const locked = isLocked();
      const full = pending.length >= MAX_IMAGES_PER_MESSAGE;
      if (attachBtnEl) {
        attachBtnEl.disabled = locked || full;
        attachBtnEl.setAttribute(
          'aria-label',
          pending.length > 0
            ? `Attach image (${pending.length} of ${MAX_IMAGES_PER_MESSAGE} attached)`
            : 'Attach image',
        );
      }
      if (fileInputEl) {
        fileInputEl.disabled = locked || full;
      }
      for (const btn of removeButtons) {
        btn.disabled = locked;
      }
      if (locked) {
        dragDepth = 0;
        formEl?.classList?.remove('drag-over');
      }
    };

    const renderPreviewStrip = () => {
      if (!previewEl || !doc) return;
      clearNodeChildren(previewEl);
      removeButtons = [];
      if (pending.length === 0) {
        previewEl.classList?.add('hidden');
        syncButtonState();
        return;
      }
      previewEl.classList?.remove('hidden');

      const locked = isLocked();
      for (const item of pending) {
        const chip = makeEl(doc, 'div', 'composer-attach-chip');
        chip.setAttribute('data-local-attachment', item.localId);

        if (item.objectUrl) {
          const thumb = makeEl(doc, 'img', 'composer-attach-thumb');
          thumb.setAttribute('src', item.objectUrl);
          thumb.setAttribute('alt', item.name);
          chip.appendChild(thumb);
        }

        const meta = makeEl(doc, 'div', 'composer-attach-meta');
        meta.appendChild(makeEl(doc, 'span', 'composer-attach-name', item.name));
        meta.appendChild(makeEl(doc, 'span', 'composer-attach-size', formatByteSize(item.bytes)));
        chip.appendChild(meta);

        const removeBtn = makeEl(doc, 'button', 'composer-attach-remove', '×');
        removeBtn.type = 'button';
        removeBtn.disabled = locked;
        removeBtn.setAttribute('data-remove-attachment', item.localId);
        removeBtn.setAttribute('aria-label', `Remove ${item.name}`);
        removeBtn.setAttribute('title', `Remove ${item.name}`);
        removeBtn.addEventListener('click', () => {
          remove(item.localId);
        });
        removeButtons.push(removeBtn);
        chip.appendChild(removeBtn);

        previewEl.appendChild(chip);
      }
      syncButtonState();
    };

    const addFiles = (fileList) => {
      if (isLocked()) return { added: 0, rejected: [] };
      const files = [];
      if (fileList && typeof fileList.length === 'number') {
        for (let i = 0; i < fileList.length; i += 1) {
          if (fileList[i]) files.push(fileList[i]);
        }
      }
      if (files.length === 0) return { added: 0, rejected: [] };

      let added = 0;
      const rejected = [];

      for (const file of files) {
        if (pending.length >= MAX_IMAGES_PER_MESSAGE) {
          rejected.push(`Maximum ${MAX_IMAGES_PER_MESSAGE} images per message.`);
          break;
        }
        const check = validateClientImageFile(file);
        if (!check.ok) {
          rejected.push(check.error);
          continue;
        }
        let objectUrl = '';
        if (urlApi && typeof urlApi.createObjectURL === 'function') {
          try {
            objectUrl = urlApi.createObjectURL(file);
          } catch {
            objectUrl = '';
          }
        }
        localSeq += 1;
        pending.push({
          localId: `local-att-${instanceToken}-${localSeq}`,
          file,
          name: check.name,
          mimeType: check.mimeType,
          bytes: check.bytes,
          objectUrl,
          uploadedRef: null,
        });
        added += 1;
      }

      if (added > 0) {
        renderPreviewStrip();
        onChange();
      }
      if (rejected.length > 0) {
        onNotice(rejected[0], 'err');
      }
      return { added, rejected };
    };

    const remove = (localId) => {
      if (isLocked()) return false;
      const idx = pending.findIndex((item) => item.localId === localId);
      if (idx === -1) return false;
      const [removed] = pending.splice(idx, 1);
      revokeItemUrl(removed);
      renderPreviewStrip();
      onChange();
      return true;
    };

    const clearSubmitted = (localIds) => {
      if (!Array.isArray(localIds) || localIds.length === 0 || pending.length === 0) return 0;
      const drop = new Set(localIds);
      const next = [];
      let removedCount = 0;
      for (const item of pending) {
        if (drop.has(item.localId)) {
          revokeItemUrl(item);
          removedCount += 1;
        } else {
          next.push(item);
        }
      }
      if (removedCount === 0) return 0;
      pending = next;
      renderPreviewStrip();
      onChange();
      return removedCount;
    };

    const clear = () => {
      if (pending.length === 0) return;
      for (const item of pending) revokeItemUrl(item);
      pending = [];
      renderPreviewStrip();
      onChange();
    };

    const destroy = () => {
      for (const item of pending) revokeItemUrl(item);
      pending = [];
      removeButtons = [];
      dragDepth = 0;
      formEl?.classList?.remove('drag-over');
    };

    const setEnabled = (nextEnabled) => {
      enabled = Boolean(nextEnabled);
      syncButtonState();
    };

    const payloadSignature = () =>
      pending
        .map((item) => `${item.localId}:${item.bytes}:${item.name}:${item.uploadedRef?.id || ''}`)
        .join('|');

    const uploadPending = async () => {
      if (uploading) {
        return { ok: false, status: 0, error: 'Image upload already in progress.' };
      }
      if (pending.length === 0) return { ok: true, ids: [], refs: [], localIds: [] };
      if (!fetchFn) {
        return { ok: false, status: 0, error: 'Upload transport unavailable.' };
      }

      const batch = pending.slice();
      const localIds = batch.map((item) => item.localId);
      const refs = [];
      const ids = [];

      uploading = true;
      syncButtonState();
      try {
        for (const item of batch) {
          if (item.uploadedRef && isSafeAttachmentId(item.uploadedRef.id)) {
            refs.push(item.uploadedRef);
            ids.push(item.uploadedRef.id);
            continue;
          }
          let body;
          const headers = { Accept: 'application/json' };
          if (FormDataCtor) {
            const fd = new FormDataCtor();
            fd.append('file', item.file, item.name);
            body = fd;
          } else {
            body = item.file;
            headers['Content-Type'] = item.mimeType || 'application/octet-stream';
            headers['X-Attachment-Name'] = item.name;
          }

          let resp;
          try {
            resp = await fetchFn('/desk/attachments', {
              method: 'POST',
              credentials: 'same-origin',
              headers,
              body,
            });
          } catch {
            return {
              ok: false,
              status: 0,
              error: 'Network error uploading image — draft & attachments preserved for retry.',
            };
          }

          let parsed = null;
          try {
            const txt = await resp.text();
            parsed = txt ? JSON.parse(txt) : null;
          } catch {
            parsed = null;
          }

          if (resp.status === 401) {
            onUnauthorized();
            return {
              ok: false,
              status: 401,
              error: 'Session locked (401) — reload to unlock with passkey. Draft preserved.',
            };
          }
          if (resp.status === 403) {
            return {
              ok: false,
              status: 403,
              error: 'Image upload refused (403 same-origin or device check). Draft preserved.',
            };
          }
          if (resp.status === 413) {
            return {
              ok: false,
              status: 413,
              error: parsed?.error || `${item.name} exceeds 5 MiB upload limit.`,
            };
          }
          if (!resp.ok || !parsed?.attachment || !isSafeAttachmentId(parsed.attachment.id)) {
            return {
              ok: false,
              status: resp.status,
              error: parsed?.error || `Image upload failed (HTTP ${resp.status}).`,
            };
          }
          item.uploadedRef = parsed.attachment;
          refs.push(parsed.attachment);
          ids.push(parsed.attachment.id);
        }

        return { ok: true, ids, refs, localIds };
      } finally {
        uploading = false;
        syncButtonState();
      }
    };

    const handlePasteEvent = (ev) => {
      if (!ev || !ev.clipboardData) return false;
      const files = extractImageFilesFromClipboard(ev.clipboardData);
      if (files.length === 0) return false;

      let plainText = '';
      if (typeof ev.clipboardData.getData === 'function') {
        try {
          plainText = String(ev.clipboardData.getData('text/plain') || '');
        } catch {
          plainText = '';
        }
      }
      if (!plainText.trim() && typeof ev.preventDefault === 'function') {
        ev.preventDefault();
      }
      if (isLocked()) {
        onNotice('Wait for the current send to finish before modifying attachments.', 'warn');
        return true;
      }
      addFiles(files);
      return true;
    };

    const handleDragEnter = (ev) => {
      if (!dataTransferHasFiles(ev?.dataTransfer)) return;
      ev.preventDefault?.();
      if (isLocked()) {
        dragDepth = 0;
        formEl?.classList?.remove('drag-over');
        return;
      }
      dragDepth += 1;
      formEl?.classList?.add('drag-over');
    };

    const handleDragOver = (ev) => {
      if (!dataTransferHasFiles(ev?.dataTransfer)) return;
      ev.preventDefault?.();
      if (isLocked()) {
        if (ev.dataTransfer) {
          try {
            ev.dataTransfer.dropEffect = 'none';
          } catch {
            // Ignore readonly dropEffect on synthetic events.
          }
        }
        formEl?.classList?.remove('drag-over');
        return;
      }
      if (ev.dataTransfer) {
        try {
          ev.dataTransfer.dropEffect = 'copy';
        } catch {
          // Ignore readonly dropEffect on synthetic events.
        }
      }
      formEl?.classList?.add('drag-over');
    };

    const handleDragLeave = (ev) => {
      if (dragDepth > 0) dragDepth -= 1;
      if (dragDepth <= 0) {
        dragDepth = 0;
        formEl?.classList?.remove('drag-over');
      }
      if (ev && ev.target === formEl && !ev.relatedTarget) {
        dragDepth = 0;
        formEl?.classList?.remove('drag-over');
      }
    };

    const handleDropEvent = (ev) => {
      dragDepth = 0;
      formEl?.classList?.remove('drag-over');
      if (!ev || !ev.dataTransfer) return false;
      const files = extractFilesFromDataTransfer(ev.dataTransfer);
      if (files.length === 0) return false;
      ev.preventDefault?.();
      if (isLocked()) {
        onNotice('Wait for the current send to finish before modifying attachments.', 'warn');
        return false;
      }
      addFiles(files);
      return true;
    };

    if (attachBtnEl && fileInputEl) {
      attachBtnEl.addEventListener('click', () => {
        if (isLocked() || pending.length >= MAX_IMAGES_PER_MESSAGE) return;
        fileInputEl.click?.();
      });
    }
    if (fileInputEl) {
      fileInputEl.addEventListener('change', () => {
        if (!isLocked() && fileInputEl.files && fileInputEl.files.length > 0) {
          addFiles(fileInputEl.files);
        }
        try {
          fileInputEl.value = '';
        } catch {
          // Ignore readonly value on mock inputs.
        }
      });
    }
    if (textInputEl) {
      textInputEl.addEventListener('paste', handlePasteEvent);
    }
    if (formEl) {
      formEl.addEventListener('dragenter', handleDragEnter);
      formEl.addEventListener('dragover', handleDragOver);
      formEl.addEventListener('dragleave', handleDragLeave);
      formEl.addEventListener('drop', handleDropEvent);
    }

    syncButtonState();

    return {
      addFiles,
      remove,
      clear,
      clearSubmitted,
      destroy,
      setEnabled,
      isLocked,
      hasPending: () => pending.length > 0,
      count: () => pending.length,
      getPending: () =>
        pending.map((item) => ({
          localId: item.localId,
          name: item.name,
          mimeType: item.mimeType,
          bytes: item.bytes,
          objectUrl: item.objectUrl,
          uploadedId: item.uploadedRef?.id || '',
        })),
      payloadSignature,
      uploadPending,
      handlePasteEvent,
      handleDropEvent,
      renderPreviewStrip,
    };
  };

  const api = Object.freeze({
    MAX_IMAGES_PER_MESSAGE,
    MAX_IMAGE_BYTES,
    ALLOWED_MIME_TYPES,
    SAFE_ATTACHMENT_ID_RE,
    isAllowedMimeType,
    isSafeAttachmentId,
    attachmentURL,
    formatByteSize,
    formatDimensions,
    validateClientImageFile,
    extractImageFilesFromClipboard,
    extractFilesFromDataTransfer,
    normalizeTimelineAttachments,
    renderTimelineAttachments,
    createAttachmentsController,
  });

  const target = typeof window === 'undefined' ? globalThis : window;
  target.qmDeskAttachments = api;
})();
