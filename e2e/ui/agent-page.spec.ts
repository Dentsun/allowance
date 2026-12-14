import { expect, test } from '@playwright/test';
import { continueToAgent, createAgent, signUp } from './helpers';

// The local stack offers no card issuer, so the agent page is wallet-only (scenario B22).
test('the agent page of a wallet-only gateway shows no card', { tag: '@no-issuer' }, async ({ page }) => {
  await signUp(page);
  await createAgent(page, 'ui wallet only');
  await continueToAgent(page, 'ui wallet only');
  // Exact: the closed "i" note also holds these words, and it is hidden.
  await expect(page.getByText('USDC wallet', { exact: true }).first()).toBeVisible();
  await expect(page.getByText(/card/i)).toHaveCount(0);
});

// ADR 0075: the run panel has copy buttons (no clipboard assertion), the prompt to paste only once a task is queued,
// and never the key.
test('the run panel offers copy buttons and shows the prompt once a task is queued', async ({ page }) => {
  await signUp(page);
  const key = await createAgent(page, 'ui run panel');
  await continueToAgent(page, 'ui run panel');

  const panel = page.locator('#mcp-client');
  await expect(panel.getByRole('heading', { name: 'Run this agent' })).toBeVisible();
  await expect(panel.locator('[data-copy="claude-add-gateway"]')).toBeVisible();
  await expect(panel.locator('[data-copy="mcp-url"]')).toBeVisible();
  await expect(panel.locator('[data-copy="run-prompt"]')).toHaveCount(0);

  await page.getByLabel('Give the agent a task').fill('buy one NFT');
  await page.getByLabel('Who runs it').selectOption('outside');
  await page.getByRole('button', { name: 'Queue task' }).click();
  await expect(panel.locator('[data-copy="run-prompt"]')).toBeVisible();
  await expect(panel.locator('#run-prompt')).toContainText('start_task');
  expect((await panel.innerHTML()).includes(key), 'the run panel shows the key').toBe(false);
});

// A waiting purchase needs a seller to pay, which the scenario suite drives (B25); here only the setting that makes one wait.
test('the rules form sets when the agent asks the owner first', async ({ page }) => {
  await signUp(page);
  await createAgent(page, 'ui ask first');
  await continueToAgent(page, 'ui ask first');

  const rules = page.locator('.rows', { hasText: 'Ask me first' });
  const form = page.locator('#edit-rules');
  await form.getByLabel('Ask me first').selectOption('above');
  await form.getByLabel('Amount to ask above (USD)').fill('3.00');
  await form.getByRole('button', { name: 'Save rules' }).click();
  await expect(page.getByText('Rules saved.')).toBeVisible();
  await expect(rules.getByText('Over $3.00')).toBeVisible();

  await form.getByLabel('Ask me first').selectOption('always');
  await form.getByRole('button', { name: 'Save rules' }).click();
  await expect(rules.getByText('Every purchase')).toBeVisible();
});
