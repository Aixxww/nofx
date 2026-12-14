import { secp256k1 } from '@noble/curves/secp256k1.js'
import { keccak_256 } from '@noble/hashes/sha3.js'
import { bytesToHex } from '@noble/hashes/utils.js'
import { API_BASE, getAuthHeaders, handleJSONResponse } from './helpers'

export interface GeneratedWallet {
  address: string
  private_key: string
}

// EIP-55 checksummed rendering of a 20-byte address. This matches the format
// the removed Go endpoint produced via go-ethereum's common.Address.Hex().
function toChecksumAddress(addressBytes: Uint8Array): string {
  const lower = bytesToHex(addressBytes)
  const hash = bytesToHex(keccak_256(new TextEncoder().encode(lower)))
  let out = '0x'
  for (let i = 0; i < lower.length; i++) {
    out += parseInt(hash[i], 16) >= 8 ? lower[i].toUpperCase() : lower[i]
  }
  return out
}

/**
 * Derive the wallet for a 32-byte secp256k1 secret key: the address is the
 * last 20 bytes of keccak256(uncompressed public key without the 0x04
 * prefix), EIP-55 checksummed; the private key is 0x-prefixed lowercase hex.
 * Exported for tests. Throws on an invalid secret key.
 */
export function walletFromSecretKey(secretKey: Uint8Array): GeneratedWallet {
  const publicKey = secp256k1.getPublicKey(secretKey, false)
  const addressHash = keccak_256(publicKey.slice(1))
  return {
    address: toChecksumAddress(addressHash.slice(-20)),
    private_key: `0x${bytesToHex(secretKey)}`,
  }
}

export interface HyperliquidConnectConfig {
  chain: string
  signatureChainId: string
}

export interface HyperliquidSignature {
  r: string
  s: string
  v: number
}

export interface HyperliquidAccountSummary {
  address: string
  accountValue: number
  withdrawable: number
  totalMarginUsed: number
  unrealizedPnl: number
  openPositions: number
  /** Spot ("main wallet") USDC balance on Hyperliquid */
  spotUsdc: number
  /** Spot USDC not locked by open orders, transferable to perp */
  spotUsdcAvailable: number
  updatedAt: number
}

export interface HyperliquidAgentInfo {
  name: string
  address: string
  validUntil: number // unix milliseconds
}

export interface HyperliquidAgentResponse {
  agent: HyperliquidAgentInfo | null // the NOFX-managed agent, null when none approved
  agents: HyperliquidAgentInfo[] // every approved agent for the wallet
  builderApproved: boolean // live maxBuilderFee state for the NOFX builder
}

export const walletApi = {
  /**
   * Generate a fresh Hyperliquid agent wallet locally in the browser.
   * The former POST /wallet/generate endpoint was deleted with the backend
   * wallet package in P2, and the keypair is meant to be held client-side
   * (it is persisted only through the encrypted exchange-config update), so
   * it is generated here with @noble/curves instead of on the server.
   */
  async generateWallet(): Promise<GeneratedWallet> {
    return walletFromSecretKey(secp256k1.utils.randomSecretKey())
  },

  async getHyperliquidConnectConfig(): Promise<HyperliquidConnectConfig> {
    const res = await fetch(`${API_BASE}/hyperliquid/connect-config`, {
      headers: getAuthHeaders(),
    })
    return handleJSONResponse<HyperliquidConnectConfig>(res)
  },

  async getHyperliquidAccount(
    address: string
  ): Promise<HyperliquidAccountSummary> {
    const res = await fetch(
      `${API_BASE}/hyperliquid/account?address=${encodeURIComponent(address)}`,
      { headers: getAuthHeaders() }
    )
    return handleJSONResponse<HyperliquidAccountSummary>(res)
  },

  async getHyperliquidAgent(
    address: string
  ): Promise<HyperliquidAgentResponse> {
    const res = await fetch(
      `${API_BASE}/hyperliquid/agent?address=${encodeURIComponent(address)}`,
      { headers: getAuthHeaders() }
    )
    return handleJSONResponse<HyperliquidAgentResponse>(res)
  },

  async submitHyperliquidApproval(
    action: Record<string, unknown>,
    nonce: number,
    signature: HyperliquidSignature
  ) {
    const res = await fetch(`${API_BASE}/hyperliquid/submit-exchange`, {
      method: 'POST',
      headers: getAuthHeaders(),
      body: JSON.stringify({ action, nonce, signature }),
    })
    return handleJSONResponse<{ success: boolean; response?: unknown }>(res)
  },
}
