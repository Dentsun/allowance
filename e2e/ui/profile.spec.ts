import { expect, test } from '@playwright/test';
import { continueToAgent, createAgent, heading, signUp } from './helpers';

// The profile page exists only when the gateway offers a card issuer (scenario B22); the tag keeps these off a stack that offers none.
test('save the profile, then the agent page says Ships to', { tag: '@issuer' }, async ({ page }) => {
  const email = await signUp(page);
  await page.getByRole('link', { name: 'Profile' }).click();
  await expect(heading(page, 'Profile')).toBeVisible();
  const fields: [string, string][] = [
    ['Full name', 'Ada Lovelace'],
    ['Email', email],
    ['Phone (optional)', '+15551234567'],
    ['Address line 1', '1 Test Street'],
    ['Address line 2 (optional)', 'Apt 2'],
    ['City', 'Springfield'],
    ['Region', 'OR'],
    ['Postal code', '97477'],
    ['Country', 'us'],
  ];
  for (const [label, value] of fields) {
    await page.getByLabel(label, { exact: true }).fill(value);
  }
  await page.getByRole('button', { name: 'Save profile' }).click();
  await expect(page.getByText('Profile saved.')).toBeVisible();
  await expect(page.getByLabel('Country', { exact: true })).toHaveValue('US');

  await page.getByRole('link', { name: 'Agents' }).click();
  await expect(heading(page, 'Agents')).toBeVisible();
  await createAgent(page, 'shipper');
  await continueToAgent(page, 'shipper');
  await expect(page.getByText('Ships to Springfield, OR')).toBeVisible();
});

test('an agent page without a profile says goods are declined', { tag: '@issuer' }, async ({ page }) => {
  await signUp(page);
  await createAgent(page, 'no profile');
  await continueToAgent(page, 'no profile');
  await expect(page.getByText('No checkout profile: goods purchases are declined until you add one.')).toBeVisible();
  await page.getByRole('link', { name: 'Add a profile' }).click();
  await expect(heading(page, 'Profile')).toBeVisible();
});
