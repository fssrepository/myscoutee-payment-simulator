(() => {
  const endpoint = '/configuration-session';
  const form = document.querySelector('#configuration-form');
  const requiresHold = document.querySelector('#requires-hold');
  const requires3ds = document.querySelector('#requires-3ds');
  const saveButton = document.querySelector('#save-button');
  const message = document.querySelector('#message');
  const activeProviderLogo = document.querySelector('#active-provider-logo');
  const activeCashOnlyWordmark = document.querySelector('#active-cash-only-wordmark');
  const parentOrigin = (() => {
    try { return new URL(document.referrer).origin; } catch { return '*'; }
  })();
  let currentConfiguration = {
    provider: 'none',
    requiresHold: false, requires3ds: false
  };

  function showMessage(text, error = false) {
    message.textContent = text;
    message.classList.toggle('error', error);
  }

  async function request(options, url = endpoint) {
    const response = await fetch(url, options);
    const body = await response.json().catch(() => ({}));
    if (!response.ok) throw new Error(body.error || 'The simulator rejected this request.');
    return body;
  }

  function selectedProvider() {
    return form.querySelector('input[name="provider"]:checked')?.value || 'none';
  }

  function syncControls() {
    const provider = selectedProvider();
    requiresHold.disabled = provider === 'none';
    if (requiresHold.disabled) requiresHold.checked = false;
    requires3ds.disabled = provider === 'none';
    if (requires3ds.disabled) requires3ds.checked = false;
    const cashOnly = provider === 'none';
    activeCashOnlyWordmark.hidden = !cashOnly;
    activeProviderLogo.hidden = cashOnly;
    if (!cashOnly) {
      activeProviderLogo.src = `/simulator-ui/${provider}.svg`;
      activeProviderLogo.alt = provider === 'barion' ? 'Barion' : 'Stripe';
    }
  }

  function apply(configuration) {
    currentConfiguration = {
      provider: ['none', 'stripe', 'barion'].includes(configuration.provider)
        ? configuration.provider
        : 'none',
      requiresHold: configuration.requiresHold === true,
      requires3ds: configuration.requires3ds === true
    };
    const provider = currentConfiguration.provider;
    const input = form.querySelector(`input[name="provider"][value="${provider}"]`);
    if (input) input.checked = true;
    requiresHold.checked = provider !== 'none' && currentConfiguration.requiresHold;
    requires3ds.checked = provider !== 'none' && currentConfiguration.requires3ds;
    syncControls();
    window.parent.postMessage({
      source: 'myscoutee-payment-simulator',
      type: 'configuration',
      provider
    }, parentOrigin);
  }

  form.addEventListener('change', event => {
    if (event.target?.name !== 'provider') return;
    syncControls();
    showMessage('');
  });

  form.addEventListener('submit', async event => {
    event.preventDefault();
    saveButton.disabled = true;
    showMessage('');
    try {
      const provider = selectedProvider();
      apply(await request({
        method: 'PUT',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ provider, requires3ds: requires3ds.checked, requiresHold: requiresHold.checked })
      }));
      showMessage(provider === 'none'
        ? 'Cash-only test configuration saved.'
        : 'Test configuration saved. New registrations and payments will use this provider.');
    } catch (error) {
      showMessage(error.message || 'Could not save test configuration.', true);
    } finally {
      saveButton.disabled = false;
    }
  });

  request().then(apply).catch(error => showMessage(error.message || 'Could not load test configuration.', true));
})();
