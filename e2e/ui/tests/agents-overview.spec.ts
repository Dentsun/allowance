import { expect, test } from '@playwright/test';

// Needs e2e/ui/playwright.config.ts (task A6.10), whose baseURL is ALLOWANCE_UI_URL. The agent key shown after a create
// is never read, logged or attached.
// The local stack offers no card issuer, so the band has no card figure (scenario B22).
test('the overview band totals the agents that answered', { tag: '@no-issuer' }, async ({ page }) => {
  await page.goto('/signup');
  await page.getByLabel('Email').fill(`overview-${Date.now()}@example.com`);
  await page.getByLabel('Password').fill('correct horse battery');
  await page.getByRole('button', { name: 'Create account' }).click();
  await expect(page).toHaveURL(/\/agents$/);

  for (const name of ['Overview one', 'Overview two']) {
    await page.getByLabel('Name', { exact: true }).fill(name);
    await page.getByLabel('Cap per purchase (USD)').fill('1.50');
    await page.getByLabel('Daily limit (USD)').fill('10.00');
    await page.getByLabel('Allow any seller').check();
    await page.getByRole('button', { name: 'Create agent' }).click();
    await page.getByLabel('I saved the agent key').check();
    await page.getByRole('button', { name: 'Continue to agent' }).click();
    await page.goto('/agents');
  }

  const band = page.locator('#overview');
  await expect(band).toBeVisible();
  await expect(band.getByText(/card/i)).toHaveCount(0);
  // Two new wallets hold nothing, so the USDC total is zero and both agents answered.
  await expect(band.locator('.kpi', { hasText: 'USDC balance' }).getByText('0.00 USDC')).toBeVisible();
  await expect(band.getByText('did not answer')).toHaveCount(0);
  await expect(page.getByRole('row')).toHaveCount(3); // the header and the two agents
});
