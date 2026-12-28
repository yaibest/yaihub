// SPDX-License-Identifier: Apache-2.0
// 请求记录里的步骤和错误代码，写成人能看懂的话。错误代码来自网关，见 internal/gateway。
import type { RequestLog, RequestStage } from '../api/types.ts'
import { externalOf } from './targets.ts'

/** 步骤和它的说明，按先后顺序。 */
export const STAGES: readonly (readonly [RequestStage, string, string])[] = [
  ['auth', '核对密钥', ''],
  ['limit', '等限流的名额', ''],
  ['read', '收请求', '调用方上传请求内容的时间'],
  ['route', '找服务', ''],
  ['pick', '选副本', ''],
  ['queue', '排队', '副本都满了，在网关里等空位'],
  ['connect', '连副本', ''],
  ['wait', '等引擎返回', '到引擎给出第一段内容为止，包括在引擎里排队'],
  ['generate', '引擎陆续返回', '第一段内容之后'],
]
export const stageLabel = (stage: RequestStage): string => STAGES.find(([key]) => key === stage)?.[1] ?? stage

/** 错误代码 → [原因, 下一步]。 */
const CODES: Record<string, readonly [string, string]> = {
  missing_api_key: ['没有带密钥', '请求头里要有 Authorization: Bearer <API 密钥>。'],
  invalid_api_key: ['密钥无效', '密钥写错了，或已经吊销。'],
  invalid_person: ['体验页的身份证明无效', '刷新页面重试。还不行时，核对控制面和网关所在机器的时间。'],
  expired_api_key: ['密钥已过期', '延长它的有效期，或换一个新的。'],
  paused_api_key: ['密钥已暂停', '它的主人停用了、离开了项目，或太久没有登录。调用方收到的错误信息里写了怎么恢复。'],
  invalid_token: ['短期令牌无效', '令牌写错了，或签发它的密钥已经吊销。'],
  expired_token: ['短期令牌已过期', '重新换取一个。'],
  api_key_required: ['要用密钥，不能用短期令牌', '用 API 密钥换取短期令牌。'],
  token_service_mismatch: ['短期令牌用错了服务', '为要用的服务另外换取令牌。'],
  benchmark_replica_unavailable: ['压测的副本不可用', '重新开始压测。'],
  not_ready: ['网关还没有拿到配置', '确认控制面已启动，网关连得上它。'],
  unknown_url: ['网关不提供这个接口', '检查调用方写的地址。'],
  method_not_allowed: ['请求方法不对', '大多数接口用 POST。'],
  rate_limit_exceeded: ['超过限额', '降低频率，或调大密钥、项目的限额。'],
  insufficient_quota: ['额度用完了', '等到下一天或下个月，或调大用完的那一层。调用方收到的错误信息里写了是哪一层。'],
  max_inflight_exceeded: ['同时处理的请求太多', '等前面的请求结束，或调大密钥、项目的限额。'],
  max_sessions_exceeded: ['实时会话太多', '关掉不用的会话，或调大密钥、项目的限额。'],
  sessions_full: ['实时会话已满', '等其他会话结束，或增加副本。'],
  invalid_request: ['请求内容不对', '调用方收到的错误信息里写了是哪里不对。'],
  request_too_large: ['请求太大', '缩小图片、音频，或减少内容。'],
  unsupported_media_type: ['请求格式不支持', '用 JSON；上传文件时用表单。'],
  media_url_not_allowed: ['不允许下载这个网址的文件', '把内容直接放进请求，或在系统设置里允许这个域名。'],
  model_not_found: ['没有这个服务，或密钥不能用它', '核对服务名，和密钥能访问的服务。'],
  endpoint_not_supported: ['服务不支持这个接口', '换用支持它的服务。'],
  background_not_supported: ['不支持在后台生成', '去掉 background，或改用流式请求。'],
  previous_response_not_found: ['找不到之前的响应', '保存它的副本已经停止，重新开始对话。'],
  voice_not_allowed: ['音色不能用在这个服务里', '换一个音色，或调整它的使用范围。'],
  voice_not_supported: ['引擎不支持上传的音色', '用引擎自带的音色，或换一个服务。'],
  voice_unavailable: ['暂时取不到音色', '确认网关连得上控制面。'],
  voice_register_failed: ['副本没有接受这个音色', '看副本日志里的原因。'],
  overloaded: ['忙不过来', '副本都在处理上限那么多的请求，排队的也满了或等得太久。增加副本，或给服务设备用目标。'],
  no_available_replica: ['没有可用的副本', '看部署的状态，或增加副本。'],
  external_not_allowed: ['项目没有放行外部来源', '服务会把请求发到公司外面，而服务或密钥所在的项目没有放行，所以没有发。需要的话，请管理员在“系统设置 → 外部来源”里放行。'],
  external_limit: ['外部来源这个月的上限用完了', '等到下个月，或请管理员在“系统设置 → 外部来源”里调大。'],
  external_refused: ['外部来源拒绝了请求', '多半是对方不认我们的密钥、欠费，或没有这个模型。请管理员核对外部来源的地址、凭据和模型名。'],
  replica_unreachable: ['连不上副本', '看副本的状态，和节点的连通性检查。'],
  replica_disconnected: ['副本中途断开', '看副本日志，引擎可能重启或崩溃了。'],
  replica_error: ['引擎返回了错误', '调用方收到的就是引擎的原话；也可以看副本日志。'],
  request_timeout: ['超过总时长上限', '改用流式请求，或调大服务的总时长上限。'],
  stream_idle_timeout: ['引擎太久没有新内容', '看副本是不是卡住了，或调大服务的流式间隔上限。'],
  client_closed: ['调用方先断开', '调用方等不及，或自己的超时设得太短。'],
}

/** 由外部来源处理时，和副本不一样的说法。 */
const OUTSIDE_CODES: typeof CODES = {
  replica_unreachable: ['连不上外部来源', '看网关所在的机器能不能访问它的地址，要不要经过代理。'],
  replica_disconnected: ['外部来源中途断开', '重试；常常这样时，联系对方。'],
  replica_error: ['外部来源返回了错误', '调用方收到的就是对方的原话。'],
}
const explain = (r: RequestLog) => (externalOf(r.deployment) === undefined ? undefined : OUTSIDE_CODES[r.code ?? '']) ?? CODES[r.code ?? '']

/** 一句话的原因。 */
export const reason = (r: RequestLog): string => (r.code ? (explain(r)?.[0] ?? r.code) : `慢在“${stageLabel(r.stage)}”`)

const SLOW: Partial<Record<RequestStage, string>> = {
  limit: '限额快用完了。调大密钥或项目的限额。',
  read: '调用方的网络慢，或上传的内容很大。',
  queue: '副本都满了。增加副本，或把急用的密钥调成高的请求优先级。',
  connect: '看节点的连通性检查；换过副本时，前一个副本连不上。',
  wait: '引擎忙不过来，或请求很长。看副本的排队数，考虑增加副本。',
}
/** 下一步做什么。 */
export const advice = (r: RequestLog): string => (r.code ? explain(r)?.[1] : SLOW[r.stage]) ?? ''

/** 毫秒，写成合适的单位。 */
export const span = (ms: number | undefined): string =>
  ms === undefined ? '—' : ms < 1 ? '不到 1 毫秒' : ms < 1000 ? `${Math.round(ms)} 毫秒` : `${(ms / 1000).toLocaleString('zh-CN', { maximumFractionDigits: ms < 10_000 ? 1 : 0 })} 秒`
