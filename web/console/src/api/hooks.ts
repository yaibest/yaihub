// SPDX-License-Identifier: Apache-2.0
// 多个页面共用的读取。
import { api } from './client.ts'
import { useCan } from '../lib/permissions.ts'
import { useQuery } from './query.ts'

// 使用者看不到部署、节点、模型，不去读
export const useDeployments = () => useQuery(useCan('platform.read') ? 'deployments' : null, () => api('get', '/deployments'))
export const useNodes = () => useQuery(useCan('platform.read') ? 'nodes' : null, () => api('get', '/nodes'))
export const useServices = () => useQuery('services', () => api('get', '/services'))
export const useModels = () => useQuery(useCan('platform.read') ? 'models' : null, () => api('get', '/models'))
export const useEngines = () => useQuery('engines', () => api('get', '/engines'), 0)
export const usePresets = () => useQuery('presets', () => api('get', '/presets'), 0)
export const useSecrets = () => useQuery('secrets', () => api('get', '/secrets'), 0)
export const useExternals = () => useQuery(useCan('platform.read') ? 'external-providers' : null, () => api('get', '/external-providers'))
export const useSettings = () => useQuery('settings', () => api('get', '/settings'), 0)
/** 成本后面写的货币。平台不换算，只是一个标签。 */
export const useCurrency = (): string => useSettings().data?.currency || '元'
export const useProjects = () => useQuery('projects', () => api('get', '/projects'), 30_000)
export const usePools = () => useQuery('pools', () => api('get', '/pools'), 30_000)
export const useVoices = () => useQuery('voices', () => api('get', '/voices'), 30_000)
export const useEngineVersions = (engine: string | null) =>
  useQuery(
    engine === null ? null : `engine-versions/${engine}`,
    () => api('get', '/engines/{engine}/versions', { path: { engine: engine ?? '' } }),
    0,
  )
