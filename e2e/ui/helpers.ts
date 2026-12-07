import { randomUUID } from 'node:crypto';
import { expect, type BrowserContext, type Page } from '@playwright/test';

// One password per worker process; the owner behind each test is new, so tests never share state.
export const password = `pw-${randomUUID()}`;

export const newEmail = (): string => `ui-${randomUUID()}@example.com`;

export const heading = (page: Page, name: string) => page.getByRole('heading', { level: 1, name });

export const hasSession = async (context: BrowserContext): Promise<boolean> =>
  (await context.cookies()).some((c) => c.name === 'allowance_session');

// A boosted form swaps the page without a navigation, so the tests wait on page content, not on the URL.
export async function signUp(page: Page, email = newEmail()): Promise<string> {
  await page.goto('/signup');
  await page.getByLabel('Email').fill(email);
  await page.getByLabel('Password').fill(password);
  await page.getByRole('button', { name: 'Create account' }).click();
  await expect(heading(page, 'Agents')).toBeVisible();
  return email;
}

// createAgent fills the create form and stops on the page that shows the key once. The key is returned for the
// caller's in-memory checks and is never put in an assertion message, a log line or a file.
export async function createAgent(page: Page, name: string): Promise<string> {
  await page.getByLabel('Name', { exact: true }).fill(name);
  await page.getByLabel('Cap per purchase (USD)').fill('1.50');
  await page.getByLabel('Daily limit (USD)').fill('10.00');
  await page.getByLabel('Allowed sellers').fill('seller.example');
  await page.getByRole('button', { name: 'Create agent' }).click();
  await expect(heading(page, 'Agent created')).toBeVisible();
  return (await page.locator('#agent-key').innerText()).trim();
}

export const looksLikeAgentKey = (s: string): boolean => /^alw_[0-9A-Za-z]{43}$/.test(s);

// continueToAgent confirms the key was saved and opens the agent's own page.
export async function continueToAgent(page: Page, name: string): Promise<void> {
  await page.getByLabel('I saved the agent key').check();
  await page.getByRole('button', { name: 'Continue to agent' }).click();
  await expect(heading(page, name)).toBeVisible();
}
