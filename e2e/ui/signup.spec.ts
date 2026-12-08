import { expect, test } from '@playwright/test';
import { signUp } from './helpers';

test('sign-up lands on the agents list', async ({ page, context }) => {
  await signUp(page);
  await expect(page.getByText('No agents yet.')).toBeVisible();
  const session = (await context.cookies()).find((c) => c.name === 'allowance_session');
  expect(session?.httpOnly, 'the session cookie is HTTP-only').toBe(true);
});
