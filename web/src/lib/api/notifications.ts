import { API_BASE, httpClient } from './helpers'

/**
 * Telegram notification settings (P24b restore, notification subset).
 * The bot token is write-only from the client's perspective: GET returns
 * has_token + a masked hint, never the token itself.
 */
export interface TelegramConfig {
  has_token: boolean
  token_hint?: string
  chat_id: string
  enabled: boolean
  notify_open: boolean
  notify_close: boolean
  notify_breaker: boolean
  notify_trader_error: boolean
}

export interface TelegramConfigUpdate {
  /** Omit/empty = keep stored token; "__clear__" = remove it. */
  bot_token?: string
  chat_id?: string
  enabled?: boolean
  notify_open?: boolean
  notify_close?: boolean
  notify_breaker?: boolean
  notify_trader_error?: boolean
}

export const notificationApi = {
  async getTelegramConfig(): Promise<TelegramConfig> {
    const result = await httpClient.get<TelegramConfig>(
      `${API_BASE}/telegram/config`,
      { silent: true }
    )
    if (!result.success) throw new Error('Failed to fetch Telegram config')
    return result.data!
  },

  async updateTelegramConfig(
    update: TelegramConfigUpdate
  ): Promise<TelegramConfig> {
    const result = await httpClient.request<TelegramConfig>(
      `${API_BASE}/telegram/config`,
      { method: 'PUT', data: update, silent: true }
    )
    if (!result.success) throw new Error('Failed to save Telegram config')
    return result.data!
  },

  async sendTelegramTest(): Promise<void> {
    const result = await httpClient.request<{ message: string }>(
      `${API_BASE}/telegram/test`,
      { method: 'POST', silent: true }
    )
    if (!result.success) {
      throw new Error(result.message || 'Failed to send test message')
    }
  },
}
