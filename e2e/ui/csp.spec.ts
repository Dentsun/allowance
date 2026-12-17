import { expect, test } from '@playwright/test';
import { continueToAgent, createAgent, heading, signUp } from './helpers';

declare global {
  interface Window {
    __cspViolations: string[];
  }
}

test('every page loads with no console errors and no CSP violation events', async ({ page }) => {
  const problems: string[] = [];
  page.on('console', (m) => {
    if (m.type() === 'error') problems.push(`console error on ${page.url()}: ${m.text()}`);
  });
  page.on('pageerror', (e) => problems.push(`page error on ${page.url()}: ${e.message}`));
  // An init script is not itself subject to the page's CSP, and it runs again in every new document.
  await page.addInitScript(() => {
    window.__cspViolations = [];
    document.addEventListener('securitypolicyviolation', (e) => {
      window.__cspViolations.push(`${e.violatedDirective} blocked ${e.blockedURI}`);
    });
  });
  const check = async (where: string) => {
    const seen = await page.evaluate(() => window.__cspViolations.splice(0));
    problems.push(...seen.map((v) => `CSP violation on ${where}: ${v}`));
  };

  // The agent page loads sign.js (ADR 0101); a script the policy blocked would show as a violation, one it never asked
  // for as no response.
  let signScript = 0;
  page.on('response', (r) => { if (new URL(r.url()).pathname === '/static/sign.js') signScript = r.status(); });

  await page.goto('/signup');
  await check('/signup');
  await page.goto('/login');
  await check('/login');
  await signUp(page);
  await check('/agents');
  await createAgent(page, 'ui csp');
  await check('the key page');
  await continueToAgent(page, 'ui csp');
  await expect(page.locator('#activity-status')).toHaveText('Live.');
  await check('the agent page');
  expect(signScript, 'the agent page loads /static/sign.js').toBe(200);
  // The body is hx-boosted, so this click is an htmx navigation the policy must allow; the agent page exists on every stack.
  await page.getByRole('link', { name: 'Wallets' }).click();
  await expect(heading(page, 'Wallets')).toBeVisible();
  await check('/wallets');
  // The connections page exists on a gateway that offers a card issuer or, with none, is not hosted (scenario B22).
  if ((await page.getByRole('link', { name: 'Connections' }).count()) > 0) {
    await page.goto('/connections');
    await check('/connections');
    // The webhook's secret is shown in the reply to the form, so that page is checked too. A hosted gateway has no form.
    if ((await page.getByRole('button', { name: 'Set webhook' }).count()) > 0) {
      await page.getByLabel('Address').fill('https://hooks.example/csp');
      await page.getByRole('button', { name: 'Set webhook' }).click();
      await expect(heading(page, 'Webhook set')).toBeVisible();
      await check('the webhook secret page');
    }
  }

  expect(problems).toEqual([]);
});
