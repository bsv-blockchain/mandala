import { registryIsLive, type OverlayRegistryRow } from '@bsv/mandala/registry'

interface QueryState<T> {
  isSuccess: boolean
  isError: boolean
  data: T | undefined
  error: unknown
}

export interface RegistryGateView {
  /** 'unknown' until the issuer-signed registry read succeeds: a failed read never reads as Off. */
  gate: 'on' | 'off' | 'unknown'
  /** Offer to open or re-attach the chain only when both reads succeeded and the wallet holds no authorization. */
  needsOpen: boolean
  /** The first failed read's message (a 401 for clock skew says so), else null. */
  error: string | null
}

/** What the Identities page may claim from the registry and registry-auth queries. */
export function registryGateView (
  registry: QueryState<OverlayRegistryRow[]>,
  auth: QueryState<unknown>
): RegistryGateView {
  const failed = registry.isError ? registry.error : auth.isError ? auth.error : null
  const error = failed == null ? null : failed instanceof Error ? failed.message : String(failed)
  const gate = registry.isSuccess ? (registryIsLive(registry.data ?? []) ? 'on' : 'off') : 'unknown'
  const needsOpen = registry.isSuccess && auth.isSuccess && auth.data == null
  return { gate, needsOpen, error }
}
