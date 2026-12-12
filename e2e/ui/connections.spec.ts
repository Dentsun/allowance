import { expect, test } from '@playwright/test';
import { heading, signUp } from './helpers';

// The local stack offers no card issuer, so its pages are wallet-only (scenario B22). The tag keeps this test off a
// stack that offers one.
test('the pages have no Connections or Profile link and no connections page', { tag: '@no-issuer' }, async ({ page }) => {
  await signUp(page);
  await expect(page.getByRole('link', { name: 'Connections' })).toHaveCount(0);
  await expect(page.getByRole('link', { name: 'Profile' })).toHaveCount(0);
  const reply = await page.goto('/connections');
  expect(reply?.status()).toBe(404);
});

// A stack that offers an issuer (the fake one or the real Drizzle) shows the page that links it.
test('the connections page offers Drizzle', { tag: '@issuer' }, async ({ page }) => {
  await signUp(page);
  await page.getByRole('link', { name: 'Connections' }).click();
  await expect(heading(page, 'Connections')).toBeVisible();
  await expect(page.getByText('No issuer is linked yet.')).toBeVisible();
  await expect(page.getByLabel('Client ID')).toBeVisible();
  await expect(page.getByLabel('Client secret')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Link Drizzle' })).toBeVisible();
});
