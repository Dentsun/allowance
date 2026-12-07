import { expect, test } from '@playwright/test';
import { continueToAgent, createAgent, heading, looksLikeAgentKey, signUp } from './helpers';

test('creating an agent shows its key once', async ({ page }) => {
  await signUp(page);
  const key = await createAgent(page, 'ui key once');
  expect(looksLikeAgentKey(key), 'the key page shows an agent key').toBe(true);
  await expect(page.getByText('Shown once')).toBeVisible();

  await continueToAgent(page, 'ui key once');
  expect((await page.content()).includes(key), 'the agent page shows the key').toBe(false);
});

test('reloading the page does not show the key again', async ({ page }) => {
  await signUp(page);
  const key = await createAgent(page, 'ui reload');
  await continueToAgent(page, 'ui reload');

  await page.reload();
  await expect(heading(page, 'ui reload')).toBeVisible();
  expect((await page.content()).includes(key), 'the key is back after a reload').toBe(false);

  await page.goto('/agents');
  await expect(page.getByRole('link', { name: 'ui reload' })).toBeVisible();
  expect((await page.content()).includes(key), 'the agents list shows the key').toBe(false);
});
