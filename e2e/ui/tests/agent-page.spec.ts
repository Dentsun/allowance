import { expect, test, type APIRequestContext, type BrowserContext, type Page } from '@playwright/test';

// Needs e2e/ui/playwright.config.ts (task A6.10), whose baseURL is ALLOWANCE_UI_URL, and a stack whose Drizzle is the
// fake issuer (compose.fake-issuer.yml), reached from here at ALLOWANCE_FAKE_ISSUER_URL (default 127.0.0.1:8095). The
// agent key shown after a create and the issuer pair's secret are never read into a log, a report or an attachment.
// The tests that use it carry this tag, so make smoke, whose gateway talks to the real Drizzle, leaves them out.
const needsFakeIssuer = { tag: '@fake-issuer' };
const fakeIssuer = process.env.ALLOWANCE_FAKE_ISSUER_URL ?? 'http://127.0.0.1:8095';

// linkedAgent signs a new owner up, creates an agent through the pages, funds a fake-issuer owner with 100.00, links it
// and connects the agent with a 5.00 opening allocation. It leaves the page on the agent and returns the card.
async function linkedAgent(page: Page, context: BrowserContext, request: APIRequestContext, name: string) {
  await page.goto('/signup');
  await page.getByLabel('Email').fill(`${name.toLowerCase().replace(/\s+/g, '-')}-${Date.now().toString(36)}@example.com`); // base36: a decimal timestamp trips the PAN check
  await page.getByLabel('Password').fill('correct horse battery');
  await page.getByRole('button', { name: 'Create account' }).click();
  await expect(page).toHaveURL(/\/agents$/);

  await page.getByLabel('Name', { exact: true }).fill(name);
  await page.getByLabel('Cap per purchase (USD)').fill('1.50');
  await page.getByLabel('Daily limit (USD)').fill('10.00');
  await page.getByLabel('Allow any seller').check();
  await page.getByRole('button', { name: 'Create agent' }).click();
  await page.getByLabel('I saved the agent key').check();
  await page.getByRole('button', { name: 'Continue to agent' }).click();
  await page.goto('/agents');
  await page.getByRole('link', { name }).click();
  const agentPath = new URL(page.url()).pathname; // /agents/{id}

  // The session cookie is the owner's bearer token for the API the pages call.
  const session = (await context.cookies()).find((c) => c.name === 'allowance_session');
  expect(session).toBeDefined();
  const owner = { Authorization: `Bearer ${session!.value}` };

  const pair = await request.post(`${fakeIssuer}/fake/v1/owners`, { data: { amount_minor: 10000 } });
  expect(pair.ok()).toBeTruthy();
  const { client_id, client_secret } = await pair.json();
  const link = await request.put('/v1/issuer-connections/drizzle', {
    headers: { ...owner, 'Idempotency-Key': `link-${Date.now()}` },
    data: { client_id, client_secret },
  });
  expect(link.ok()).toBeTruthy();
  const connect = await request.post(`/v1${agentPath}/issuer`, {
    headers: { ...owner, 'Idempotency-Key': `connect-${Date.now()}` },
    data: { opening_allocation: '5.00' },
  });
  expect(connect.status()).toBe(201);
  const { card } = await connect.json(); // { last4, expiry }: the number is never in the reply
  await page.reload();
  return card as { last4: string };
}

test('the Drizzle card well shows the last four digits', needsFakeIssuer, async ({ page, context, request }) => {
  const card = await linkedAgent(page, context, request, 'Last four');
  const well = page.locator('.well-box', { hasText: 'Drizzle card' });
  await expect(well.getByText(`•••• ${card.last4}`)).toBeVisible();
  await expect(page.locator('.rows', { hasText: 'Pays with' }).getByText(`•••• ${card.last4}`)).toBeVisible();
  await expect(page.locator('body')).not.toContainText(/\b\d{13,19}\b/);
});

// The local stack offers no card issuer, so the band has no card legend (scenario B22).
test("a new agent's Today band shows no spend and no declined count", { tag: '@no-issuer' }, async ({ page }) => {
  await page.goto('/signup');
  await page.getByLabel('Email').fill(`today-${Date.now()}@example.com`);
  await page.getByLabel('Password').fill('correct horse battery');
  await page.getByRole('button', { name: 'Create account' }).click();
  await expect(page).toHaveURL(/\/agents$/);

  await page.getByLabel('Name', { exact: true }).fill('Fresh day');
  await page.getByLabel('Cap per purchase (USD)').fill('1.50');
  await page.getByLabel('Daily limit (USD)').fill('10.00');
  await page.getByLabel('Allow any seller').check();
  await page.getByRole('button', { name: 'Create agent' }).click();
  await page.getByLabel('I saved the agent key').check();
  await page.getByRole('button', { name: 'Continue to agent' }).click();

  const band = page.locator('.panel', { hasText: 'Left to spend today' });
  await expect(band.getByText('$0.00 spent of a $10.00 daily limit')).toBeVisible();
  await expect(band.getByText(/card/i)).toHaveCount(0);
  await expect(band.getByText('USDC $0.00')).toBeVisible();
  await expect(band.getByText('No payments declined by your rules today')).toBeVisible();
});

test("the Today band's i opens its explanation", async ({ page }) => {
  await page.goto('/signup');
  await page.getByLabel('Email').fill(`today-info-${Date.now()}@example.com`);
  await page.getByLabel('Password').fill('correct horse battery');
  await page.getByRole('button', { name: 'Create account' }).click();
  await expect(page).toHaveURL(/\/agents$/);

  await page.getByLabel('Name', { exact: true }).fill('Today info');
  await page.getByLabel('Cap per purchase (USD)').fill('1.50');
  await page.getByLabel('Daily limit (USD)').fill('10.00');
  await page.getByLabel('Allow any seller').check();
  await page.getByRole('button', { name: 'Create agent' }).click();
  await page.getByLabel('I saved the agent key').check();
  await page.getByRole('button', { name: 'Continue to agent' }).click();

  const note = page.locator('#today-info');
  await expect(note).toBeHidden();
  await page.getByRole('button', { name: 'About Left to spend today' }).click();
  await expect(note).toBeVisible();
  await expect(note).toContainText('midnight UTC');
  await page.keyboard.press('Escape');
  await expect(note).toBeHidden();
});

test('Add moves money onto the card and Return brings it back', needsFakeIssuer, async ({ page, context, request }) => {
  await linkedAgent(page, context, request, 'Card money');
  const well = page.locator('.well-box', { hasText: 'Drizzle card' });
  await expect(well.locator('.t-figure-lg')).toHaveText('$5.00');

  await well.getByLabel('Amount to add (USD)').fill('2.00');
  await well.getByRole('button', { name: 'Add' }).click();
  await expect(page.getByText('Added to the card.')).toBeVisible();
  await expect(well.locator('.t-figure-lg')).toHaveText('$7.00');

  await well.getByLabel('Amount to return (USD)').fill('2.00');
  await well.getByRole('button', { name: 'Return' }).click();
  await expect(page.getByText('Returned to your Drizzle main balance.')).toBeVisible();
  await expect(well.locator('.t-figure-lg')).toHaveText('$5.00');
});

test('the task row shows Spent and Model cost, and each i opens its explanation', async ({ page }) => {
  await page.goto('/signup');
  await page.getByLabel('Email').fill(`task-info-${Date.now()}@example.com`);
  await page.getByLabel('Password').fill('correct horse battery');
  await page.getByRole('button', { name: 'Create account' }).click();
  await expect(page).toHaveURL(/\/agents$/);

  await page.getByLabel('Name', { exact: true }).fill('Task info');
  await page.getByLabel('Cap per purchase (USD)').fill('1.50');
  await page.getByLabel('Daily limit (USD)').fill('10.00');
  await page.getByLabel('Allow any seller').check();
  await page.getByRole('button', { name: 'Create agent' }).click();
  await page.getByLabel('I saved the agent key').check();
  await page.getByRole('button', { name: 'Continue to agent' }).click();

  await page.getByLabel('Give the agent a task').fill('Buy nothing');
  await page.getByLabel('Who runs it').selectOption('outside');
  await page.getByRole('button', { name: 'Queue task' }).click();
  await expect(page.getByText('Task queued')).toBeVisible();

  const row = page.locator('table.list tbody tr').first();
  await expect(row.getByText('nothing', { exact: true })).toBeVisible();
  await expect(row.getByText(/^0\.00 of \d+\.\d{2} USD$/)).toBeVisible();

  const spent = page.locator('#spent-info');
  await expect(spent).toBeHidden();
  await page.getByRole('button', { name: 'About Spent' }).click();
  await expect(spent).toBeVisible();
  await expect(spent).toContainText('paid in approved purchases during this task');
  await page.keyboard.press('Escape');
  await expect(spent).toBeHidden();

  await page.getByRole('button', { name: 'About Model cost' }).click();
  await expect(page.locator('#model-cost-info')).toBeVisible();
  await expect(page.locator('#model-cost-info')).toContainText('a task you drive from your own Claude reports none');
});
