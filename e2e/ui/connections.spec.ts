import { expect, test } from '@playwright/test';
import { heading, signUp } from './helpers';

test('the connections page offers Drizzle on the local stack', async ({ page }) => {
  await signUp(page);
  await page.getByRole('link', { name: 'Connections' }).click();
  await expect(heading(page, 'Connections')).toBeVisible();
  await expect(page.getByText('No issuer is linked yet.')).toBeVisible();
  await expect(page.getByLabel('Client ID')).toBeVisible();
  await expect(page.getByLabel('Client secret')).toBeVisible();
  await expect(page.getByRole('button', { name: 'Link Drizzle' })).toBeVisible();
});
