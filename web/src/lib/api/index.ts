import { traderApi } from './traders'
import { strategyApi } from './strategies'
import { configApi } from './config'
import { dataApi } from './data'
import { walletApi } from './wallet'
import { backtestApi } from './backtest'
import { notificationApi } from './notifications'

export const api = {
  ...traderApi,
  ...strategyApi,
  ...configApi,
  ...dataApi,
  ...walletApi,
  ...backtestApi,
  ...notificationApi,
}
