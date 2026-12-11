/**
 * Structural checks that the shipped UI/pipeline modules wire the pure
 * single-flight / admin-auth / submit guards — not parallel reimplementations.
 * Reads source as the verifier's static CTA bar.
 */
import { describe, it, expect } from 'vitest'
import { existsSync, readdirSync, readFileSync } from 'node:fs'
import { resolve, dirname } from 'node:path'
import { fileURLToPath } from 'node:url'

// This file lives at app/src/; app modules resolve against it. Lib-source
// invariants are owned by @bsv/mandala's own suite (contract §8.1), not scanned here.
const appSrc = dirname(fileURLToPath(import.meta.url))

function src(rel: string): string {
  return readFileSync(resolve(appSrc, rel), 'utf8')
}

/** Every shipped `.ts`/`.tsx` under `src`, relative to it (test files excluded). */
function listSrc(dir = ''): string[] {
  const out: string[] = []
  for (const e of readdirSync(resolve(appSrc, dir), { withFileTypes: true })) {
    const rel = dir === '' ? e.name : `${dir}/${e.name}`
    if (e.isDirectory()) out.push(...listSrc(rel))
    else if (/\.tsx?$/.test(e.name) && !/\.test\.tsx?$/.test(e.name)) out.push(rel)
  }
  return out
}

describe('robustness wiring (shipped source)', () => {
  it('main.tsx configures no basket and gates on readMandalaConfig', () => {
    const m = src('main.tsx')
    expect(m).not.toMatch(/basket\s*:/)
    expect(m).not.toContain("'p mandala'")
    expect(m).toContain('readMandalaConfig(')
    expect(src('context/WalletContext.tsx')).toContain('configError')
    expect(src('components/issuer/IdentityRegistry.tsx')).not.toContain('tm_mandala_registry')
  })

  it('the issuer console is gated on VITE_ISSUER_IDENTITY_KEY, not the overlay key', () => {
    const m = src('main.tsx')
    expect(m).toContain('VITE_ISSUER_IDENTITY_KEY: env.VITE_ISSUER_IDENTITY_KEY')
    expect(m).toContain('issuerIdentityKey=')
    const w = src('context/WalletContext.tsx')
    expect(w).not.toMatch(/isIssuer:\s*identityKey\s*===\s*overlayIdentityKey/)
    expect(w).toMatch(/isIssuer:\s*issuerIdentityKey != null && identityKey === issuerIdentityKey/)
  })

  it('the not-the-issuer screen names the configured issuer key, not the overlay key', () => {
    const t = src('components/TokenDemo.tsx')
    const start = t.indexOf('function NotIssuer(')
    expect(start).toBeGreaterThan(-1)
    const body = t.slice(start)
    expect(body).not.toContain('overlayIdentityKey')
    expect(body).toMatch(/const \{[^}]*\bissuerIdentityKey\b[^}]*\} = useWallet\(\)/)
    expect(body).toContain('{abbr(issuerIdentityKey)}')
    expect(src('context/WalletContext.tsx')).toMatch(/\n\s*issuerIdentityKey: string \| null\n/)
  })

  it('IssuerPanel and RegisterAssetStrip use sync re-entry refs + guards', () => {
    const panel = src('components/IssuerPanel.tsx')
    const reg = src('components/issuer/RegisterAssetStrip.tsx')
    expect(panel).toContain('issueStartedRef')
    expect(panel).toContain('redeemStartedRef')
    expect(panel).toContain('guardIssueSubmit')
    expect(panel).toContain('guardRedeemSubmit')
    expect(panel).toContain('isAdminAuthInFlight')
    expect(reg).toContain('startedRef')
    expect(reg).toContain('registerFlight')
    expect(reg).toContain('guardRegisterSubmit')
  })

  it('RegulatoryControls uses busyRef + admin field guards', () => {
    const s = src('components/issuer/RegulatoryControls.tsx')
    expect(s).toContain('busyRef')
    expect(s).toContain('guardAdminFields')
    expect(s).toContain('isAdminAuthInFlight')
    expect(s).toContain('BusyError')
    expect(s).toMatch(/if \(busyRef\.current\) return/)
  })

  it('IdentityRegistry mock-KYC uses registryFlight and compressed-key guard', () => {
    const ui = src('components/issuer/IdentityRegistry.tsx')
    const mut = src('hooks/useRegistryMutations.ts')
    expect(ui).toContain('registryFlight')
    expect(ui).toContain('guardIdentityKey')
    expect(ui).toContain('startedRef')
    expect(ui).toContain('Re-attach identity chain')
    expect(ui).toContain('handleOpen')
    expect(mut).toContain('mockKycOpen')
    expect(mut).toContain('mockKycAdmit')
    expect(mut).toContain('mockKycRevoke')
  })

  it('useIssuerMutations wraps register in registerFlight and pre-gates amounts', () => {
    const s = src('hooks/useIssuerMutations.ts')
    expect(s).toContain('registerFlight.run')
    expect(s).toContain('guardIssueSubmit')
    expect(s).toContain('guardRedeemSubmit')
    expect(s).toContain('guardRegisterSubmit')
  })

  it('register writes no fee rate; redeem gates on the treasury balance and does not pass it on', () => {
    const s = src('hooks/useIssuerMutations.ts'); const strip = src('components/issuer/RegisterAssetStrip.tsx')
    expect(s).not.toContain('feeRatePerKb'); expect(strip).not.toMatch(/feeRate/); expect(strip).toContain('validateRegisterForm(')
    expect(s).toContain('qc.getQueryData<TreasuryData>(treasuryKey'); expect(s).toMatch(/guardRedeemSubmit\(\{[\s\S]*balance/)
    const call = s.slice(s.indexOf('redeemTokens({')); expect(call.slice(0, call.indexOf('})'))).not.toContain('balance')
    const redeemBlock = s.slice(s.indexOf('const redeem = useMutation')); expect(redeemBlock).not.toMatch(/onMutate\s*:/)
    expect(redeemBlock.indexOf('guardRedeemSubmit(')).toBeLessThan(redeemBlock.indexOf('adjustTreasury('))
    expect(src('components/IssuerPanel.tsx')).toContain('safeParseAmount(')
  })

  it('A08: the console surfaces a pending reissue notify', () => {
    const rc = src('components/issuer/RegulatoryControls.tsx')
    expect(rc).toContain('notified')
    expect(rc).toMatch(/recipient notification pending/i)
  })

  it('A18: the post-mutation asset-state refresh bypasses the lib memo', () => {
    const s = src('hooks/useAssetState.ts')
    expect(s).toMatch(/resolveAssetState\([^)]*\{\s*force:\s*true\s*\}/)
  })

  it('the drain never delivers, settles or aborts itself; triggers stay wired', () => {
    const dr = src('lib/mandala/handoverDrain.ts')
    for (const banned of ['abortAction', 'deliverHandover', 'settleHandover', 'resubmitDelivered', 'localStorage']) expect(dr).not.toContain(banned)
    const w = src('context/WalletContext.tsx')
    expect(w).toMatch(/setInterval\([\s\S]*drainNow\(\)/)
    expect(w).toMatch(/drainNow\(\{\s*force:\s*true\s*\}\)/)
    expect(w).toMatch(/addEventListener\('online'/)
  })

  it('payout path uses payoutTokens unblinded with the MessageBox client', () => {
    const m = src('hooks/usePayoutMutation.ts'); expect(m).toMatch(/payoutTokens\(\{[\s\S]*blind:\s*false[\s\S]*messageBoxClient/); expect(m).toContain('payoutFlight')
    expect(m).toContain('runPayout('); expect(m).toContain('drainNow'); expect(m).toContain('.toLowerCase()')
    // no authority is spent: nothing may read or advance the admin-auth cache from a payout
    for (const banned of ['nextAuthOutpoint', 'nextAuthKeyID', 'advanceAdminAuth', 'useAdvanceAdminAuth', 'isAdminAuthInFlight', 'reconcileWallet(']) expect(m).not.toContain(banned)
    const t = src('components/issuer/TreasurySection.tsx'); expect(t).toContain('<PayoutForm'); expect(t).toContain('useTreasuryBalances')
  })

  it('B8: the Treasury send form is double-click safe and states outcomes honestly', () => {
    const f = src('components/issuer/PayoutForm.tsx')
    expect(f).toContain('startedRef'); expect(f).toContain('payoutFlight.isHeld()'); expect(f).toContain('payout.isPending')
    expect(f).toMatch(/if \(startedRef\.current \|\| payout\.isPending \|\| payoutFlight\.isHeld\(\) \|\| locked\) return/)
    expect(f).toMatch(/disabled=\{busy \|\| locked/)
    expect(f).toContain('guardPayout('); expect(f).toContain('safeParseAmount('); expect(f).toContain('outcomeLocksForm(')
    expect(f).toContain('describePayoutOutcome('); expect(f).not.toMatch(/Number\(/)
    expect(f).not.toMatch(/nothing (was )?committed/i) // only payoutFlow's refused branch may say it
  })

  it('one recovery path: reconcileWallet/reconcileNotifications are called only from handoverDrain via drainNow', () => {
    for (const f of listSrc().filter(f => f !== 'lib/mandala/handoverDrain.ts' && f !== 'context/WalletContext.tsx')) {
      expect(src(f), f).not.toMatch(/reconcileWallet\(|reconcileNotifications\(/)
    }
    const w = src('context/WalletContext.tsx')
    expect(w).not.toMatch(/reconcileWallet\(|reconcileNotifications\(/)
    expect(w).toContain('drainHandovers(')
    for (const f of listSrc()) expect(src(f), f).not.toContain('mandala.app.handover.')
  })

  it('A14/S15: the issue mutation digests the deposit ref with the issuer-keyed bankRefDigest (never a bare sha256) and passes it through the guard + issueTokens', () => {
    const panel = src('components/IssuerPanel.tsx')
    const mut = src('hooks/useIssuerMutations.ts')
    expect(panel).not.toContain('sha256')
    expect(panel).toContain('depositRef')
    expect(panel).not.toMatch(/issueRef[^\n]*UI-only/)
    expect(mut).toMatch(/bankRefDigest\(wallet[\s\S]*asset\.assetId/)
    expect(mut).toMatch(/guardIssueSubmit\(\{[\s\S]*bankRef: depositHash/)
    expect(mut).toMatch(/issueTokens\(\{[\s\S]*depositHash/)
  })

  it('admin views carry no Number() on amounts; reissue takes the frozen row amount', () => {
    const rc = src('components/issuer/RegulatoryControls.tsx'); expect(rc).not.toMatch(/Number\(reissueAmount\)/)
    expect(rc).toMatch(/ftOutput:\s*\{\s*recipient,\s*amount:\s*row\.amount\s*\}/); expect(rc).toContain('notified')
    expect(src('components/issuer/OverviewSection.tsx')).toContain('reserveRatioPct(')
    for (const f of ['OverviewSection', 'BankingMock', 'OverlayActivity', 'AuditLog', 'RegulatoryControls'])
      expect(src(`components/issuer/${f}.tsx`)).not.toContain("'@bsv/mandala/amount'")
    const bank = src('components/issuer/BankingMock.tsx')
    expect(bank).toContain('safeParseAmount('); expect(bank).not.toMatch(/type="number"/)
  })

  it('B8: the console offers no holder send, receive or holder wallet view', () => {
    for (const gone of ['components/SendTokens.tsx', 'components/ReceiveTokens.tsx', 'components/TokenWallet.tsx',
      'components/QrScanModal.tsx', 'components/holder', 'hooks/useSendMutation.ts', 'hooks/useHolderData.ts',
      'hooks/useContactsData.ts', 'lib/mandala/sendPipeline.ts', 'lib/mandala/receiveView.ts',
      'lib/mandala/loadHolderData.ts', 'lib/mandala/holderLines.ts', 'lib/mandala/holderBalances.ts'])
      expect(existsSync(resolve(appSrc, gone)), gone).toBe(false)
    for (const f of listSrc()) {
      const s = src(f)
      // Holder hand-overs and BRC-207 holder views need the wallet host's ledger (bsv-desktop / bsv-wallet).
      for (const banned of ['sendHandover', 'deliverHandover', 'settleHandover', 'receiveHandovers', 'internalizeAction',
        "'p color balance", 'p color assets', 'sendFlight'])
        expect(s, `${f} contains ${banned}`).not.toContain(banned)
    }
    const demo = src('components/TokenDemo.tsx')
    expect(demo).not.toMatch(/path="\/(send|receive|contacts)?"/)
    expect(demo).toContain('<NotIssuer />')
    expect(demo).toContain('path="/issuer/:section"')
  })

  it('no old Mandala token residue remains in app source', () => {
    const files = listSrc() // every .ts/.tsx under src except *.test.ts
    for (const f of files) {
      const s = src(f)
      for (const banned of ["'p mandala'", 'mandala-tokens', 'decodeValue', 'transferTokens', 'receiveTokens',
        "'@bsv/mandala/amount'", "'@bsv/mandala/transfer'", "'@bsv/mandala/receive'", "'@bsv/mandala/tokens'", 'formatAmountPlain', 'tm_mandala_registry',
        'mandala.app.handover.' /* the old queue key prefix; the lock name 'mandala.app.handovers' has no trailing dot */, 'handoverQueue', 'localQueueStore'])
        expect(s, `${f} contains ${banned}`).not.toContain(banned)
      expect(s, `${f} uses the removed BASKET`).not.toMatch(/\bBASKET\b/) // TREASURY_BASKET is allowed (no word boundary after '_')
    }
  })
})
