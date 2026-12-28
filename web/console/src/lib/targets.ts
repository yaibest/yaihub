// SPDX-License-Identifier: Apache-2.0
// 服务的目标：部署、部署里的适配器，或者外部来源的一个模型。
import type { ServiceTarget } from '../api/types.ts'
import { href } from './router.ts'

export type Target = Omit<ServiceTarget, 'weight'>

/** 目标的名字，也用来区分目标。同一个部署可以出现多次：基础模型一次，每个适配器一次。 */
export const targetKey = (t: Target): string =>
  t.external ? `外部 ${t.external} · ${t.model}` : t.adapter ? `${t.deployment} · ${t.adapter}` : (t.deployment ?? '')

const PREFIX = 'external/'
/** 用量、请求记录里的目标是外部来源时，返回它的名字。 */
export const externalOf = (target: string | undefined): string | undefined =>
  target?.startsWith(PREFIX) ? target.slice(PREFIX.length) : undefined

/** 用量、请求记录里的目标，写给人看。 */
export const targetText = (target: string): string => {
  const external = externalOf(target)
  return external === undefined ? target : `外部来源 ${external}`
}
export const targetHref = (target: string): string => (externalOf(target) === undefined ? href('deployments', target) : href('settings', 'external'))
