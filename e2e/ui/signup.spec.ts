import { expect, test } from '@playwright/test';
import { heading, signUp } from './helpers';

test('sign-up lands on the agents list', async ({ page, context }) => {
  await signUp(page);
  await expect(heading(page, 'Agents')).toBeVisible();
  await expect(page.getByText('No agents yet.')).toBeVisible();
  const session = (await context.cookies()).find((c) => c.name === 'allowance_session');
  expect(session?.httpOnly, 'the session cookie is HTTP-only').toBe(true);
});
