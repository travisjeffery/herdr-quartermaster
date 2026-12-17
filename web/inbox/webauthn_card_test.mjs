import test from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import vm from 'node:vm';

const script = readFileSync(new URL('./webauthn.js', import.meta.url), 'utf8');

// UI plumbing only; the virtual authenticator in the Go tests verifies the
// ceremony. The credential API here just signals when the gesture reaches it.
test('phone choice is reviewed, then verified directly on a second tap', async () => {
  const buttons = [];
  const hidden = {};
  const makeButton = (label) => ({
    textContent: label, handlers: {}, focus() {}, remove() {},
    getAttribute(key) { return this[key]; },
    addEventListener(key, fn) { this.handlers[key] = fn; },
  });
  const choice = Object.assign(makeButton('Answer 2. Blue'), { name: 'choice', value: '2' });
  const textarea = { value: 'test note', readOnly: false };
  let submit, submitted = false, options, getCalled = false;
  const form = {
    hasAttribute: (key) => key === 'data-passkey-card',
    getAttribute: (key) => ({ 'data-webauthn-approval': 'tap', 'data-webauthn-choice': 'text', 'data-webauthn-token': 'test' })[key],
    querySelectorAll: () => [choice],
    querySelector: (sel) => sel.startsWith('textarea') ? textarea : hidden[sel.match(/name="([^"]+)"/)?.[1]],
    appendChild: (el) => el.type === 'button' ? buttons.push(el) : hidden[el.name] = el,
    addEventListener: (_, fn) => { submit = fn; },
  };
  const document = {
    getElementById: () => null,
    querySelectorAll: () => [form],
    createElement: (tag) => tag === 'button' ? makeButton('') : {},
  };
  const bytes = new Uint8Array([0]);
  vm.runInNewContext(script, {
    document, window: { PublicKeyCredential: {} }, atob, btoa, Uint8Array,
    navigator: { credentials: { get: ({ publicKey }) => {
      getCalled = true;
      assert.equal(publicKey.userVerification, 'required');
      return { id: 'fixture', rawId: bytes, type: 'public-key', response: { authenticatorData: bytes, clientDataJSON: bytes, signature: bytes } };
    } } },
    fetch: async (path, init) => {
      assert.equal(path, '/desk/auth/assertion/options');
      options = JSON.parse(init.body);
      return { ok: true, text: async () => JSON.stringify({ challenge_id: 'test', publicKey: { challenge: 'AA', userVerification: 'required' } }) };
    },
    HTMLFormElement: { prototype: { submit() { assert.equal(this, form); submitted = true; } } },
  });
  choice.handlers.click(); // exercise the submitter fallback as well
  const done = submit({ preventDefault() {} });
  await new Promise(setImmediate);
  assert.deepEqual(options, { kind: 'tap', token: 'test', choice: '2', text: 'test note' });
  assert.equal(textarea.readOnly, true);
  assert.equal(submitted || getCalled, false);
  assert.equal(buttons[0].textContent, 'Verify with passkey: Answer 2. Blue');
  buttons[0].handlers.click();
  assert.equal(getCalled, true); // synchronous with deliberate verify gesture
  await done;
  assert.equal(submitted, true);
  assert.equal(hidden.choice.value, options.choice);
  assert.equal(hidden.webauthn_challenge_id.value, 'test');
});

test('ordinary panel forms use the generic approval binder and panel submit', async () => {
  const hidden = {};
  let submit, panelSubmitted = false, requested;
  const choice = { name: 'choice', value: '1', type: 'submit', handlers: {}, addEventListener(key, fn) { this.handlers[key] = fn; }, getAttribute: () => null };
  const form = {
    hasAttribute: () => false,
    getAttribute: (key) => ({ 'data-webauthn-approval': 'tap', 'data-webauthn-choice': '1', 'data-webauthn-token': 'ordinary' })[key],
    querySelectorAll: () => [choice],
    querySelector: (sel) => sel.startsWith('textarea') || sel.startsWith('select') ? null : hidden[sel.match(/name="([^"]+)"/)?.[1]],
    appendChild: (el) => { hidden[el.name] = el; },
    addEventListener: (_, fn) => { submit = fn; },
  };
  const document = {
    getElementById: () => null,
    querySelectorAll: () => [],
    createElement: () => ({}),
  };
  const bytes = new Uint8Array([0]);
  const window = { PublicKeyCredential: {} };
  vm.runInNewContext(script, {
    document, window, atob, btoa, Uint8Array,
    navigator: { credentials: { get: () => ({ id: 'fixture', rawId: bytes, type: 'public-key', response: { authenticatorData: bytes, clientDataJSON: bytes, signature: bytes } }) } },
    fetch: async (path, init) => {
      requested = { path, body: JSON.parse(init.body) };
      return { ok: true, text: async () => JSON.stringify({ challenge_id: 'ordinary-test', publicKey: { challenge: 'AA', userVerification: 'required' } }) };
    },
    HTMLFormElement: { prototype: { submit() { assert.fail('panel form must not navigate'); } } },
  });
  assert.equal(window.qmBindTapConfirmation(form, {}, {
    signal: { aborted: false },
    setBusy() {},
    submit(f) { assert.equal(f, form); panelSubmitted = true; },
    refuse() { assert.fail('ordinary form should not be refused'); },
  }), true);
  await submit({ preventDefault() {}, submitter: choice });
  assert.deepEqual(requested.body, { kind: 'tap', token: 'ordinary', choice: '1' });
  assert.equal(panelSubmitted, true);
  assert.equal(hidden.webauthn_challenge_id.value, 'ordinary-test');
});
