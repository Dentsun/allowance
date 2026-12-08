import { expect, test } from '@playwright/test';
import { continueToAgent, createAgent, signUp } from './helpers';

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
  await page.goto('/connections');
  await check('/connections');

  expect(problems).toEqual([]);
});
