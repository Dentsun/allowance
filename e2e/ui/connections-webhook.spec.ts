import { expect, test } from '@playwright/test';
import { heading, signUp } from './helpers';

// Webhooks are on for every gateway but a hosted one, so this runs on the plain stack and on one with an issuer. The
// address is only stored here; no event is sent, so nothing needs to listen at it. The secret is read for its shape
// only and never put in an assertion message, a log line or a file.
const address = 'https://hooks.example/allowance';

test('set a webhook, see its secret once, see the address on Connections, remove it', { tag: '@webhooks' }, async ({ page }) => {
  await signUp(page);
  await page.getByRole('link', { name: 'Connections' }).click();
  await expect(heading(page, 'Connections')).toBeVisible();
  await expect(page.getByText('No webhook is set.')).toBeVisible();

  await page.getByLabel('Address').fill(address);
  await page.getByRole('button', { name: 'Set webhook' }).click();
  await expect(heading(page, 'Webhook set')).toBeVisible();
  expect(((await page.locator('#webhook-secret').innerText()) ?? '').trim()).toMatch(/^whsec_[0-9A-Za-z]{43}$/);
  await expect(page.getByText(address)).toBeVisible();

  await page.getByLabel('I saved the webhook secret').check();
  await page.getByRole('button', { name: 'Continue to Connections' }).click();
  await expect(heading(page, 'Connections')).toBeVisible();
  await expect(page.getByText(address)).toBeVisible();
  await expect(page.locator('body')).not.toContainText('whsec_');

  await page.getByRole('button', { name: 'Remove' }).click();
  await expect(page.getByText('Webhook removed.')).toBeVisible();
  await expect(page.getByText('No webhook is set.')).toBeVisible();
  await expect(page.getByText(address)).toHaveCount(0);
});

test('an address the gateway refuses reads as a sentence', { tag: '@webhooks' }, async ({ page }) => {
  await signUp(page);
  await page.getByRole('link', { name: 'Connections' }).click();
  await expect(heading(page, 'Connections')).toBeVisible();
  await page.getByLabel('Address').fill('ftp://hooks.example/allowance');
  await page.getByRole('button', { name: 'Set webhook' }).click();
  await expect(page.getByRole('alert')).toContainText('That address was not accepted.');
  await expect(page.getByLabel('Address')).toHaveValue('ftp://hooks.example/allowance');
});
