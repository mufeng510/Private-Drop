import { expect, test } from '@playwright/test';
import { api, ensureAdmin, injectSession, PASSWORD, totpCode, USERNAME } from './helpers';

test('enables TOTP in the browser and requires it only for the admin gate', async ({ browser }) => {
  const admin = await ensureAdmin();
  const context = await browser.newContext();
  const page = await context.newPage();
  await injectSession(context, admin);
  await page.goto('/admin');
  // Enrolling a factor is MFA-gated. The injected admin grant unlocks the UI
  // directly (passkey.spec.ts refreshes it after registering its own factor).
  await expect(page.getByRole('heading', { name: '账号与安全' }).first()).toBeVisible({ timeout: 15_000 });

  await page.getByRole('button', { name: '设置动态验证码' }).click();
  const secret = (await page.locator('code').first().innerText()).trim();
  expect(secret.length).toBeGreaterThan(10);
  await page.locator('input[inputmode="numeric"]').first().fill(totpCode(secret));
  await page.getByRole('button', { name: '启用 TOTP' }).click();
  await expect.poll(async () => {
    const me = await api('/api/auth/me', { headers: { Authorization: `Bearer ${admin.token}` } });
    const user = me.user as { hasTotp?: boolean } | undefined;
    return Boolean(user?.hasTotp);
  }).toBe(true);

  // Signing in needs only the password; the second factor is required again
  // when entering the admin area (unchanged AdminGate flow).
  await page.evaluate(() => {
    sessionStorage.setItem('pd.no-restore', '1');
    localStorage.clear();
  });
  await page.goto('/login');
  await page.getByLabel('用户名').fill(USERNAME);
  await page.getByLabel('密码').fill(PASSWORD);
  await page.getByRole('button', { name: '登录', exact: true }).click();
  await expect(page.getByText('打开管理界面')).toBeVisible({ timeout: 15_000 });

  await page.getByRole('button', { name: '打开管理界面' }).click();
  await expect(page.getByRole('heading', { name: '管理界面二次验证' })).toBeVisible({ timeout: 15_000 });
  await page.locator('input[inputmode="numeric"]').first().fill(totpCode(secret));
  await page.getByRole('button', { name: '验证并进入' }).click();
  await expect(page.getByRole('navigation', { name: '管理界面' })).toBeVisible({ timeout: 15_000 });
  await context.close();
});
