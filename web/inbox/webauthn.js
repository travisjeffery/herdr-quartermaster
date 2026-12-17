(() => {
  'use strict';

  const b64urlToBytes = (str) => {
    const clean = String(str || '').replace(/-/g, '+').replace(/_/g, '/');
    const pad = clean.length % 4 === 0 ? '' : '='.repeat(4 - (clean.length % 4));
    const bin = atob(clean + pad);
    const out = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i += 1) {
      out[i] = bin.charCodeAt(i);
    }
    return out;
  };

  const bytesToB64url = (buf) => {
    const bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
    let bin = '';
    for (let i = 0; i < bytes.length; i += 1) {
      bin += String.fromCharCode(bytes[i]);
    }
    return btoa(bin).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
  };

  const postJSON = async (path, payload) => {
    const resp = await fetch(path, {
      method: 'POST',
      credentials: 'same-origin',
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json',
      },
      body: JSON.stringify(payload || {}),
    });
    const raw = await resp.text();
    let body = null;
    try {
      body = JSON.parse(raw);
    } catch {
      body = null;
    }
    return { ok: resp.ok, status: resp.status, body, raw };
  };

  const setStatus = (el, msg, isErr) => {
    if (!el) return;
    el.textContent = msg || '';
    el.className = isErr ? 'wa-status err' : 'wa-status';
  };

  const prepareRequestOptions = (opts) => {
    const pk = {
      challenge: b64urlToBytes(opts.challenge),
      rpId: opts.rpId,
      timeout: opts.timeout || 120000,
      userVerification: opts.userVerification || 'preferred',
    };
    if (Array.isArray(opts.allowCredentials) && opts.allowCredentials.length > 0) {
      pk.allowCredentials = opts.allowCredentials.map((c) => ({
        type: c.type || 'public-key',
        id: b64urlToBytes(c.id),
      }));
    }
    return pk;
  };

  const serializeAssertion = (cred) => {
    const resp = cred.response;
    const out = {
      id: cred.id,
      rawId: bytesToB64url(cred.rawId),
      type: cred.type,
      response: {
        authenticatorData: bytesToB64url(resp.authenticatorData),
        clientDataJSON: bytesToB64url(resp.clientDataJSON),
        signature: bytesToB64url(resp.signature),
      },
    };
    if (resp.userHandle && resp.userHandle.byteLength > 0) {
      out.response.userHandle = bytesToB64url(resp.userHandle);
    }
    return out;
  };

  const prepareCreationOptions = (opts) => {
    const pk = {
      challenge: b64urlToBytes(opts.challenge),
      rp: opts.rp,
      user: {
        id: b64urlToBytes(opts.user.id),
        name: opts.user.name,
        displayName: opts.user.displayName,
      },
      pubKeyCredParams: opts.pubKeyCredParams,
      timeout: opts.timeout || 120000,
      attestation: opts.attestation || 'none',
      authenticatorSelection: opts.authenticatorSelection || {
        residentKey: 'preferred',
        userVerification: 'preferred',
      },
    };
    if (Array.isArray(opts.excludeCredentials) && opts.excludeCredentials.length > 0) {
      pk.excludeCredentials = opts.excludeCredentials.map((c) => ({
        type: c.type || 'public-key',
        id: b64urlToBytes(c.id),
      }));
    }
    return pk;
  };

  const serializeAttestation = (cred) => ({
    id: cred.id,
    rawId: bytesToB64url(cred.rawId),
    type: cred.type,
    response: {
      attestationObject: bytesToB64url(cred.response.attestationObject),
      clientDataJSON: bytesToB64url(cred.response.clientDataJSON),
    },
  });

  const requireWebAuthnAPI = (statusEl) => {
    if (!window.PublicKeyCredential || !navigator.credentials) {
      setStatus(statusEl, 'WebAuthn passkeys are not supported in this browser context (requires HTTPS).', true);
      return false;
    }
    return true;
  };

  const initUnlock = () => {
    const btn = document.getElementById('qm-unlock-btn');
    if (!btn) return;
    const statusEl = document.getElementById('qm-unlock-status');
    const redirectDesk = btn.getAttribute('data-redirect-desk') === '1';

    btn.addEventListener('click', async () => {
      if (!requireWebAuthnAPI(statusEl)) return;
      btn.disabled = true;
      setStatus(statusEl, 'Requesting passkey challenge…', false);
      try {
        const optRes = await postJSON('/desk/auth/login/options', {});
        if (!optRes.ok || !optRes.body || !optRes.body.publicKey) {
          setStatus(statusEl, (optRes.body && optRes.body.error) || 'Could not start passkey sign-in.', true);
          btn.disabled = false;
          return;
        }
        setStatus(statusEl, 'Complete the passkey prompt in your browser or authenticator…', false);
        const cred = await navigator.credentials.get({
          publicKey: prepareRequestOptions(optRes.body.publicKey),
        });
        if (!cred) {
          setStatus(statusEl, 'Passkey sign-in was cancelled.', true);
          btn.disabled = false;
          return;
        }
        setStatus(statusEl, 'Verifying passkey assertion…', false);
        const verRes = await postJSON('/desk/auth/login/verify', {
          challenge_id: optRes.body.challenge_id,
          assertion: serializeAssertion(cred),
        });
        if (!verRes.ok) {
          setStatus(statusEl, (verRes.body && verRes.body.error) || 'Passkey verification failed.', true);
          btn.disabled = false;
          return;
        }
        setStatus(statusEl, 'Unlocked — loading Desk…', false);
        if (redirectDesk) {
          window.location.assign('/desk');
        } else {
          window.location.reload();
        }
      } catch (err) {
        setStatus(statusEl, (err && err.message) || 'Passkey sign-in failed or was cancelled.', true);
        btn.disabled = false;
      }
    });
  };

  const initEnroll = () => {
    const form = document.getElementById('qm-enroll-form');
    if (!form) return;
    const codeInput = document.getElementById('qm-enroll-code');
    const submitBtn = document.getElementById('qm-enroll-btn');
    const statusEl = document.getElementById('qm-enroll-status');
    const doneEl = document.getElementById('qm-enroll-done');

    if (window.location.hash && window.location.hash.startsWith('#code=')) {
      const hashCode = decodeURIComponent(window.location.hash.slice('#code='.length));
      if (codeInput && hashCode) {
        codeInput.value = hashCode;
      }
      if (window.history && typeof window.history.replaceState === 'function') {
        window.history.replaceState(null, '', '/desk/auth/enroll');
      }
    }

    form.addEventListener('submit', async (ev) => {
      ev.preventDefault();
      if (!requireWebAuthnAPI(statusEl)) return;
      const code = codeInput ? codeInput.value.trim() : '';
      if (!code) {
        setStatus(statusEl, 'Enter the one-time enrollment code shown in your terminal.', true);
        return;
      }
      if (submitBtn) submitBtn.disabled = true;
      setStatus(statusEl, 'Validating enrollment ceremony…', false);
      try {
        const optRes = await postJSON('/desk/auth/enroll/options', { code });
        if (!optRes.ok || !optRes.body || !optRes.body.publicKey) {
          setStatus(statusEl, (optRes.body && optRes.body.error) || 'Could not start passkey enrollment.', true);
          if (submitBtn) submitBtn.disabled = false;
          return;
        }
        setStatus(statusEl, 'Save the new passkey in Bitwarden, your security key, or platform authenticator…', false);
        const cred = await navigator.credentials.create({
          publicKey: prepareCreationOptions(optRes.body.publicKey),
        });
        if (!cred) {
          setStatus(statusEl, 'Passkey registration was cancelled.', true);
          if (submitBtn) submitBtn.disabled = false;
          return;
        }
        setStatus(statusEl, 'Verifying and storing public credential…', false);
        const verRes = await postJSON('/desk/auth/enroll/verify', {
          code,
          challenge_id: optRes.body.challenge_id,
          attestation: serializeAttestation(cred),
        });
        if (!verRes.ok) {
          setStatus(statusEl, (verRes.body && verRes.body.error) || 'Passkey enrollment failed.', true);
          if (submitBtn) submitBtn.disabled = false;
          return;
        }
        const label = (verRes.body && verRes.body.label) || 'passkey';
        const alg = (verRes.body && verRes.body.algorithm) || '';
        setStatus(statusEl, `Enrolled "${label}" (${alg}). You can now unlock /desk with this passkey.`, false);
        if (codeInput) codeInput.value = '';
        if (doneEl) doneEl.classList.remove('hidden');
      } catch (err) {
        setStatus(statusEl, (err && err.message) || 'Passkey enrollment failed or was cancelled.', true);
        if (submitBtn) submitBtn.disabled = false;
      }
    });
  };

  const initLockButton = () => {
    const btn = document.getElementById('qm-lock-btn');
    if (!btn) return;
    btn.addEventListener('click', async () => {
      btn.disabled = true;
      try {
        await postJSON('/desk/auth/logout', {});
      } catch {
        // Reload regardless so the lock screen takes over.
      }
      window.location.reload();
    });
  };

  // A network round trip for exact-choice options can outlive Safari's user
  // activation. Start credentials.get directly inside a fresh button click.
  const verifyCardChoice = (form, publicKey, label, signal) => new Promise((resolve, reject) => {
    const verify = document.createElement('button');
    const back = document.createElement('button');
    verify.type = back.type = 'button';
    verify.textContent = 'Verify with passkey: ' + label;
    back.textContent = 'Change answer';
    const dismiss = () => { verify.remove(); back.remove(); signal?.removeEventListener('abort', cancel); };
    const cancel = () => { dismiss(); resolve(null); };
    if (signal?.aborted) { cancel(); return; }
    signal?.addEventListener('abort', cancel, {once:true});
    verify.addEventListener('click', () => {
      dismiss();
      try { resolve(navigator.credentials.get(signal ? { publicKey, signal } : { publicKey })); } catch (err) { reject(err); }
    }, { once: true });
    back.addEventListener('click', () => { dismiss(); resolve(null); }, { once: true });
    form.appendChild(verify);
    form.appendChild(back);
    verify.focus();
  });

  // Both the standalone page and the marked-card panel run this same ceremony.
  // The panel can cancel its presentation or render the canonical POST result.
  const bindApprovalForm = (form, statusEl, panel) => {
      const card = form.hasAttribute('data-passkey-card');
      const text = form.querySelector('textarea[name="text"]');
      let busy = false;
      let lastSubmitter = null;
      for (const b of form.querySelectorAll('button[type="submit"], input[type="submit"]')) {
        b.addEventListener('click', () => {
          lastSubmitter = b;
        });
      }
      form.addEventListener('submit', async (ev) => {
        ev.preventDefault();
        if (!requireWebAuthnAPI(statusEl)) return;

        if (busy) return;
        busy = true;
        panel?.setBusy(true);
        const submitter = ev.submitter || lastSubmitter;
        lastSubmitter = null;
        if (card && text) text.readOnly = true;
        const buttons = form.querySelectorAll('button[type="submit"]');
        for (const b of buttons) b.disabled = true;

        const kind = form.getAttribute('data-webauthn-approval') || '';
        const payload = { kind };
        if (kind === 'tap') {
          payload.token = form.getAttribute('data-webauthn-token') || '';
          const choiceAttr = submitter && submitter.getAttribute('name') === 'choice' ? submitter.value : '';
          payload.choice = choiceAttr || form.getAttribute('data-webauthn-choice') || '';
          if (text) payload.text = text.value;
        } else if (kind === 'plan') {
          payload.digest = form.getAttribute('data-webauthn-digest') || '';
          const tokInput = form.querySelector('input[name="token"]');
          payload.token = tokInput ? tokInput.value : '';
        } else if (kind === 'distill') {
          payload.id = form.getAttribute('data-webauthn-proposal-id') || '';
          payload.action = form.getAttribute('data-webauthn-action') || '';
          const tokInput = form.querySelector('input[name="token"]');
          payload.token = tokInput ? tokInput.value : '';
          const reasonInput = form.querySelector('input[name="reason"]');
          if (reasonInput) payload.reason = reasonInput.value;
        }

        const unlockButtons = () => {
          busy = false;
          panel?.setBusy(false);
          if (card && text) text.readOnly = false;
          for (const b of buttons) b.disabled = false;
        };

        setStatus(statusEl, 'Requesting target-bound passkey challenge…', false);
        try {
          const optRes = await postJSON('/desk/auth/assertion/options', payload);
          if (panel?.signal.aborted) return;
          if (!optRes.ok || !optRes.body || !optRes.body.publicKey) {
            if (panel) { panel.refuse(); return; }
            setStatus(statusEl, (optRes.body && optRes.body.error) || 'Could not request approval challenge.', true);
            unlockButtons();
            return;
          }
          setStatus(statusEl, 'Verify with your passkey to approve this exact action…', false);
          const publicKey = prepareRequestOptions(optRes.body.publicKey);
          const cred = card
            ? await verifyCardChoice(form, publicKey, submitter?.textContent.trim() || ('Answer ' + payload.choice), panel?.signal)
            : await navigator.credentials.get({ publicKey });
          if (panel?.signal.aborted) return;
          if (!cred) {
            setStatus(statusEl, 'Passkey verification cancelled (nothing was approved).', true);
            unlockButtons();
            return;
          }
          let chInput = form.querySelector('input[name="webauthn_challenge_id"]');
          if (!chInput) {
            chInput = document.createElement('input');
            chInput.type = 'hidden';
            chInput.name = 'webauthn_challenge_id';
            form.appendChild(chInput);
          }
          chInput.value = optRes.body.challenge_id || '';

          let asInput = form.querySelector('input[name="webauthn_assertion"]');
          if (!asInput) {
            asInput = document.createElement('input');
            asInput.type = 'hidden';
            asInput.name = 'webauthn_assertion';
            form.appendChild(asInput);
          }
          asInput.value = JSON.stringify(serializeAssertion(cred));

          if (submitter && submitter.getAttribute('name') === 'choice') {
            let choiceInput = form.querySelector('input[type="hidden"][name="choice"]');
            if (!choiceInput) {
              choiceInput = document.createElement('input');
              choiceInput.type = 'hidden';
              choiceInput.name = 'choice';
              form.appendChild(choiceInput);
            }
            choiceInput.value = submitter.value;
          } else {
            const staleChoice = form.querySelector('input[type="hidden"][name="choice"]');
            if (staleChoice) staleChoice.remove();
          }

          setStatus(statusEl, 'Submitting passkey-signed approval…', false);
          if (panel) await panel.submit(form);
          else HTMLFormElement.prototype.submit.call(form);
        } catch (err) {
          if (panel?.signal.aborted) return;
          setStatus(statusEl, (err && err.message) || 'Passkey verification failed or cancelled (nothing was approved).', true);
          unlockButtons();
        }
      });
  };

  window.qmBindMarkedConfirmation = (form, statusEl, panel) => {
    if (!form.hasAttribute('data-passkey-card') || form.getAttribute('data-webauthn-approval') !== 'tap') return false;
    bindApprovalForm(form, statusEl, panel);
    return true;
  };
  // The backlog side panel builds the same target-bound forms dynamically.
  // Marked cards keep their stricter binder above; ordinary self-host tap,
  // plan, and proposal forms use the shared approval binder without the
  // marked-card preflight.
  window.qmBindTapConfirmation = (form, statusEl, panel) => {
    if (!form || form.hasAttribute('data-passkey-card')) return false;
    if (!['tap', 'plan', 'distill'].includes(form.getAttribute('data-webauthn-approval'))) return false;
    bindApprovalForm(form, statusEl, panel);
    return true;
  };

  initUnlock();
  initEnroll();
  initLockButton();
  for (const form of document.querySelectorAll('form[data-webauthn-approval]')) {
    bindApprovalForm(form, document.getElementById('webauthn-status'));
  }
})();
