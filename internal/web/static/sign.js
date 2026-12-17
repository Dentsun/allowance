// Sign and confirm for an owner-held wallet (ADR 0101): the browser's own wallet (EIP-1193, window.ethereum) signs the
// payment the gateway shows, and the confirm form is posted with the expiry and the signature. No other origin is
// called, the script never sees a key, and every message is set as text.
(() => {
  const forms = document.querySelectorAll('form[data-payment]');
  const box = document.getElementById('sign-message');
  const say = (text) => { if (box) { box.textContent = text; box.hidden = false; } };
  const cli = (id) => `print it with allowancectl purchase payment ${id}, sign it, then send allowancectl purchase confirm ${id} --valid-before N --signature 0x...`;

  // sign returns a sentence for the owner when it stops; it returns nothing once the form is posted.
  const sign = async (form) => {
    const wallet = window.ethereum;
    if (!wallet || typeof wallet.request !== 'function') {
      return `No browser wallet was found, so nothing was signed. To sign this payment another way, ${cli(form.dataset.purchase)}; or reject it.`;
    }
    const reply = await fetch(form.dataset.payment, { headers: { Accept: 'application/json' } });
    if (!reply.ok) {
      return reply.status === 409
        ? 'This purchase is no longer waiting for your signature. Reload the page.'
        : 'The payment to sign could not be read, so nothing was signed. Reload the page and try again.';
    }
    const typed = await reply.json();
    const [account] = await wallet.request({ method: 'eth_requestAccounts' });
    if (String(account).toLowerCase() !== form.dataset.wallet.toLowerCase()) {
      return `The browser wallet's account is not this agent's wallet ${form.dataset.wallet}, so nothing was signed. Switch to that account in the wallet and try again.`;
    }
    const chain = '0x' + Number(typed.domain.chainId).toString(16);
    if (String(await wallet.request({ method: 'eth_chainId' })).toLowerCase() !== chain) {
      try {
        await wallet.request({ method: 'wallet_switchEthereumChain', params: [{ chainId: chain }] });
      } catch (e) {
        if (e && e.code === 4902) return `The browser wallet does not know the gateway's chain (ID ${typed.domain.chainId}), so nothing was signed. Add that chain to the wallet and try again.`;
        throw e;
      }
    }
    const signature = await wallet.request({ method: 'eth_signTypedData_v4', params: [account, JSON.stringify(typed)] });
    form.elements.valid_before.value = typed.message.validBefore;
    form.elements.signature.value = signature;
    form.submit(); // submit() fires no submit event, so this listener does not run again
    return '';
  };

  forms.forEach((form) => form.addEventListener('submit', async (event) => {
    event.preventDefault();
    const button = form.querySelector('button');
    if (button.disabled) return;
    button.disabled = true;
    let problem;
    try {
      problem = await sign(form);
    } catch (e) {
      problem = e && e.code === 4001
        ? 'You declined in the browser wallet, so nothing was signed. The purchase is still waiting.'
        : 'The browser wallet did not sign the payment, so nothing was sent. The purchase is still waiting; try again.';
    }
    if (problem) {
      say(problem);
      button.disabled = false;
    }
  }));
})();
