/*
 * Settings: auto mode (requests choose their model, idle models are
 * unloaded), remote access through a Cloudflare tunnel and the admin
 * password, both drawn by the Z-Dash server's shell (mountTunnel,
 * mountPassword), and the version. The API's own settings (keys required,
 * the Hugging Face token) stay on the API page, next to the keys.
 */
import { mountTunnel } from '/z-dash/server/tunnel.js';
import { mountPassword } from '/z-dash/server/password.js';
import * as api from './api.js';
import { ctx } from './main.js';
import { $, M, esc, head, busyButton, switchHtml, toast, toastError, showFieldErrors, clearErrors, plural } from './ui.js';

const DS = window.DS;

/* The shell's parts hold their own state and follow their own notices; these keep them while the view shows. */
let tunnel = null;
let password = null;

function unmount() {
  if (tunnel) tunnel.destroy();
  if (password) password.destroy();
  tunnel = null;
  password = null;
}

/* ── Auto mode ────────────────────────────────────────────────────── */

function autoHtml(st) {
  const idle = st.idleMinutes ?? 15;
  return switchHtml({ id: 'auto-mode-input', label: 'Auto mode', checked: !!st.autoMode,
    hint: 'Requests choose their model by its name (<code>model</code>): Socrates loads it and unloads the one before, so only one model is in memory. Off: every request goes to the active model.' }) +
    '<form class="ds-form" id="idle-form" novalidate>' +
      '<div class="ds-field"><label class="ds-field__label" for="idle-minutes">Unload after</label>' +
        '<div class="ds-input-group">' +
          `<input class="ds-input" id="idle-minutes" type="number" inputmode="numeric" min="0" max="10080" step="1" data-field="idleMinutes" value="${esc(idle)}" aria-describedby="idle-minutes-hint">` +
          '<span class="ds-input-group__suffix" aria-hidden="true">minutes without requests</span></div>' +
        `<small class="ds-field__hint" id="idle-minutes-hint">In auto mode only. The next request loads the model again. 0: never unload. ${idle ? `Now: ${esc(plural(idle, 'minute'))}.` : 'Now: never.'}</small></div>` +
      `<div class="ds-form-actions">${busyButton('ds-btn', 'Save', 'Saving', 'Saved', 'type="submit"')}</div>` +
    '</form>';
}

export default {
  title: 'Settings',
  topics: ['settings'],

  load: () => api.get('/api/settings'),

  html(d) {
    const s = ctx.session || {};
    const who = s.open ? 'Sign-in is off' : s.via === 'tunnel' ? `${s.email}, through Cloudflare Access` : 'Admin, with the password';
    return head('Settings', 'How models are loaded, how Socrates API is reached from outside and how you sign in.') +
      '<div class="ds-stack">' +
        '<section class="ds-card" aria-labelledby="auto-title"><h2 class="ds-card__title" id="auto-title">Auto mode</h2>' +
          `<div class="ds-stack" id="auto-slot">${autoHtml(d)}</div></section>` +
        '<section class="ds-card" aria-labelledby="tunnel-title"><h2 class="ds-card__title" id="tunnel-title">Remote access</h2>' +
          '<p class="ds-muted">Open this page from anywhere through a Cloudflare tunnel: no open port, no router setup. The tunnel, its address and the login are created for you; through the tunnel, Cloudflare Access signs people in by their e-mail address. The local address and its password keep working either way. The model API stays on your network: through the tunnel it needs the Cloudflare login too.</p>' +
          '<div id="so-tunnel"></div></section>' +
        '<section class="ds-card" aria-labelledby="password-title"><h2 class="ds-card__title" id="password-title">Admin password</h2>' +
          '<div id="so-password"></div></section>' +
        '<section class="ds-card" aria-labelledby="about-title"><h2 class="ds-card__title" id="about-title">About</h2>' +
          '<ul class="ds-kv-list">' +
            `<li><span>Version</span><strong>${esc(s.version || 'dev')}</strong></li>` +
            `<li><span>Signed in</span><strong>${esc(who)}</strong></li>` +
          '</ul></section>' +
      '</div>';
  },

  mount() {
    unmount();
    tunnel = mountTunnel($('#so-tunnel'), { name: (ctx.session && ctx.session.name) || 'Socrates API', level: 3 });
    password = mountPassword($('#so-password'), ctx.session);
  },

  update(d) {
    // Another browser changed them: take the new values unless someone is editing here.
    const slot = $('#auto-slot', ctx.page);
    if (slot && !slot.contains(document.activeElement)) DS.dom.morphHtml(slot, autoHtml(d));
  },

  async on(type, event) {
    const t = event.target;
    if (type === 'change' && t.id === 'auto-mode-input') {
      const want = t.checked;
      try {
        ctx.data = await api.put('/api/settings', { autoMode: want });
        toast(want ? 'Auto mode is on: requests choose their model by name.' : 'Auto mode is off: requests go to the active model, which stays loaded.');
      } catch (error) {
        t.checked = !want;
        toastError(error);
      }
      return;
    }
    if (type === 'submit' && t.id === 'idle-form') {
      event.preventDefault();
      clearErrors(t);
      const raw = $('#idle-minutes', t).value.trim();
      const minutes = Number(raw);
      if (raw === '' || !Number.isInteger(minutes)) {
        showFieldErrors(t, { idleMinutes: 'Enter whole minutes: 0 (never unload) up to 10 080.' });
        return;
      }
      try {
        ctx.data = await M.busy($('[type="submit"]', t), () => api.put('/api/settings', { idleMinutes: minutes }));
        DS.dom.morphHtml($('#auto-slot', ctx.page), autoHtml(ctx.data));
        toast(minutes ? `Idle models are unloaded after ${plural(minutes, 'minute')}.` : 'Idle models stay loaded.');
      } catch (error) {
        if (!showFieldErrors(t, error.fields)) toastError(error);
      }
    }
  },

  leave() {
    unmount();
  },
};
