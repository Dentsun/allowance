import { execFileSync } from 'node:child_process';
import { mkdtempSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { expect, test, type Page } from '@playwright/test';
import { continueToAgent, heading, signUp } from './helpers';

// ADR 0101: an owner-held wallet's waiting payment is signed by the browser's own wallet. The browser here has none, so
// the first test injects a stand-in window.ethereum whose signature comes from the Go command
// internal/chaintest/ownersign/standin, built once per worker. That command also makes the throwaway key, funds its
// address on the stack's Anvil and has the agent pay the sample seller. The key and the agent key travel on its stdin
// and stdout only, never in an argument, a log or an assertion message.

declare global {
  interface Window {
    ethereum?: { request(args: { method: string; params?: unknown[] }): Promise<unknown> };
    standinSign(typedData: string): Promise<string>;
    standinLog(line: string): void;
  }
}

const repo = path.resolve(__dirname, '..', '..');
const anvil = process.env.ALLOWANCE_ANVIL_URL ?? `http://127.0.0.1:${process.env.ALLOWANCE_ANVIL_PORT ?? '8546'}`;
const seller = 'http://seller:8080/nft/1'; // the Compose seller, as the gateway reaches it

let standinBin = '';
const standin = (args: string[], input?: object): string =>
  execFileSync(standinBin, args, { input: input ? JSON.stringify(input) : '', encoding: 'utf8', timeout: 90_000 }).trim();

test.beforeAll(async ({}, testInfo) => {
  testInfo.setTimeout(300_000); // a first build compiles go-ethereum
  standinBin = path.join(mkdtempSync(path.join(tmpdir(), 'standin-')), process.platform === 'win32' ? 'standin.exe' : 'standin');
  execFileSync('go', ['build', '-o', standinBin, './internal/chaintest/ownersign/standin'], { cwd: repo, stdio: 'inherit' });
});

// waitingPurchase signs up, creates an owner-held agent for a new funded key through the create form, and has the agent
// pay the seller, which parks the purchase for the owner. It leaves the page on the agent and returns the key and the
// agent page's path.
async function waitingPurchase(page: Page, baseURL: string, name: string): Promise<{ key: string; address: string; agentPath: string }> {
  const wallet = JSON.parse(standin(['new'])) as { key: string; address: string };
  standin(['fund', anvil, wallet.address, '10000000']);
  await signUp(page);
  await page.getByLabel('Name', { exact: true }).fill(name);
  await page.getByLabel('Cap per purchase (USD)').fill('1.50');
  await page.getByLabel('Daily limit (USD)').fill('10.00');
  await page.getByLabel('Allowed sellers').fill('seller');
  await page.getByLabel('My own wallet').check();
  await page.getByLabel('Your wallet address').fill(wallet.address);
  await page.getByRole('button', { name: 'Create agent' }).click();
  await expect(heading(page, 'Agent created')).toBeVisible();
  const agentKey = (await page.locator('#agent-key').innerText()).trim();
  await continueToAgent(page, name);
  await expect(page.locator('#wallet-custody')).toContainText('You hold this wallet');
  const agentPath = new URL(page.url()).pathname;
  expect(agentPath).toMatch(/^\/agents\/[0-9a-f-]{36}$/);

  const paid = JSON.parse(standin(['pay', `${baseURL}/mcp`, seller], { agent_key: agentKey })) as { status: string };
  expect(paid.status).toBe('awaiting_confirmation');
  return { ...wallet, agentPath };
}

test('Sign and confirm pays from the owner-held wallet with the browser wallet', async ({ page, baseURL }) => {
  test.setTimeout(180_000);
  const wallet = await waitingPurchase(page, baseURL!, 'ui own wallet');

  const calls: string[] = [];
  const problems: string[] = [];
  page.on('console', (m) => { if (m.type() === 'error') problems.push(`console error: ${m.text()}`); });
  page.on('pageerror', (e) => problems.push(`page error: ${e.message}`));
  await page.exposeFunction('standinSign', (typedData: string) => standin(['sign'], { key: wallet.key, typed_data: JSON.parse(typedData) }));
  await page.exposeFunction('standinLog', (line: string) => { calls.push(line); });
  // The stand-in starts on another chain, so the script has to ask it to switch.
  await page.addInitScript((address: string) => {
    document.addEventListener('securitypolicyviolation', (e) => window.standinLog(`csp ${e.violatedDirective} blocked ${e.blockedURI}`));
    let chainId = '0x1';
    window.ethereum = {
      async request({ method, params }) {
        window.standinLog(method);
        switch (method) {
          case 'eth_requestAccounts':
            return [address];
          case 'eth_chainId':
            return chainId;
          case 'wallet_switchEthereumChain':
            chainId = (params![0] as { chainId: string }).chainId;
            return null;
          case 'eth_signTypedData_v4':
            if (String(params![0]).toLowerCase() !== address.toLowerCase()) throw Object.assign(new Error('not this account'), { code: 4100 });
            if (chainId !== '0x7a69') throw Object.assign(new Error('wrong chain'), { code: 4901 });
            return window.standinSign(String(params![1]));
        }
        throw Object.assign(new Error(`unsupported ${method}`), { code: 4200 });
      },
    };
  }, wallet.address);
  await page.reload();

  await page.getByRole('button', { name: /^Sign and confirm/ }).click();
  await expect(page.getByText('Confirmed. The payment is starting')).toBeVisible();
  expect(calls).toEqual(['eth_requestAccounts', 'eth_chainId', 'wallet_switchEthereumChain', 'eth_signTypedData_v4']);
  expect(problems).toEqual([]);

  // The gateway pays the seller with the owner's signature; the page does not reload by itself. The page now stands on
  // the confirm form's address, so it is opened again by its own.
  const purchases = page.locator('section.panel', { hasText: 'Most recent first' });
  await expect(async () => {
    await page.goto(wallet.agentPath);
    await expect(purchases.getByText('Approved', { exact: true })).toBeVisible({ timeout: 1_000 });
  }).toPass({ timeout: 60_000 });
  await expect(page.getByRole('button', { name: /^Sign and confirm/ })).toHaveCount(0);
});

test('with no browser wallet the panel names the CLI and the purchase keeps waiting', async ({ page, baseURL }) => {
  test.setTimeout(120_000);
  await waitingPurchase(page, baseURL!, 'ui no wallet');
  await page.reload();

  await page.getByRole('button', { name: /^Sign and confirm/ }).click();
  const message = page.locator('#sign-message');
  await expect(message).toBeVisible();
  await expect(message).toContainText('No browser wallet was found');
  await expect(message).toContainText('allowancectl purchase payment');
  await expect(message).toContainText('allowancectl purchase confirm');
  await expect(page.getByRole('button', { name: /^Sign and confirm/ })).toBeEnabled();
  await expect(page.getByRole('button', { name: /^Reject/ })).toBeVisible();
});
