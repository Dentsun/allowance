import { expect, test } from '@playwright/test';
import { hasSession, heading, newEmail, password, signUp } from './helpers';

test('a wrong password says so and starts no session', async ({ page, context }) => {
  const email = newEmail();
  await signUp(page, email);
  await page.getByRole('button', { name: 'Log out' }).click();
  await expect(heading(page, 'Log in')).toBeVisible();

  await page.getByLabel('Email').fill(email);
  await page.getByLabel('Password').fill(`${password}-wrong`);
  await page.getByRole('button', { name: 'Log in' }).click();

  await expect(page.getByRole('alert')).toHaveText('The email or password is wrong.');
  expect(await hasSession(context), 'a session cookie was set').toBe(false);
  await page.goto('/agents');
  await expect(heading(page, 'Log in')).toBeVisible();
});

test('log out returns to log-in', async ({ page, context }) => {
  await signUp(page);
  expect(await hasSession(context), 'no session after sign-up').toBe(true);
  await page.getByRole('button', { name: 'Log out' }).click();
  await expect(heading(page, 'Log in')).toBeVisible();
  expect(await hasSession(context), 'the session cookie survived log-out').toBe(false);
});
