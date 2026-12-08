import { expect, test } from '@playwright/test';
import { continueToAgent, createAgent, signUp } from './helpers';

test('an agent with no card link says the card is not connected', async ({ page }) => {
  await signUp(page);
  await createAgent(page, 'ui no card');
  await continueToAgent(page, 'ui no card');
  await expect(page.getByText('No card is connected.')).toBeVisible();
});
