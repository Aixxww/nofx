import { hexToBytes } from '@noble/hashes/utils.js'
import { describe, expect, it } from 'vitest'
import { walletApi, walletFromSecretKey } from './wallet'

// walletApi.generateWallet() used to call POST /wallet/generate, which P2
// deleted with the backend wallet package. The Hyperliquid agent keypair is
// now generated locally in the browser; these tests pin the derivation to
// the exact output format the Go endpoint produced (go-ethereum:
// crypto.GenerateKey + PubkeyToAddress().Hex() + 0x-prefixed key hex).
describe('local EVM wallet generation', () => {
  it('derives the known address for secret key 1', () => {
    const wallet = walletFromSecretKey(
      hexToBytes(
        '0000000000000000000000000000000000000000000000000000000000000001'
      )
    )
    expect(wallet.address).toBe('0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf')
    expect(wallet.private_key).toBe(
      '0x0000000000000000000000000000000000000000000000000000000000000001'
    )
  })

  it('derives the known address for the Hardhat account #0 key', () => {
    const wallet = walletFromSecretKey(
      hexToBytes(
        'ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80'
      )
    )
    expect(wallet.address).toBe('0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266')
    expect(wallet.private_key).toBe(
      '0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80'
    )
  })

  it('generateWallet returns fresh, self-consistent keypairs in endpoint format', async () => {
    const first = await walletApi.generateWallet()
    const second = await walletApi.generateWallet()

    expect(first.private_key).toMatch(/^0x[0-9a-f]{64}$/)
    expect(first.address).toMatch(/^0x[0-9a-fA-F]{40}$/)
    expect(first.private_key).not.toBe(second.private_key)
    expect(first.address).not.toBe(second.address)

    // The returned address must be the one derived from the returned key:
    // the component saves the key through the encrypted exchange-config
    // update and the backend re-derives the agent address from it.
    const derived = walletFromSecretKey(hexToBytes(first.private_key.slice(2)))
    expect(derived.address).toBe(first.address)
  })
})
