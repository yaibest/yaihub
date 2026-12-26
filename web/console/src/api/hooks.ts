// SPDX-License-Identifier: Apache-2.0
// 多个页面共用的读取。
import { api } from './client.ts'
import { useQuery } from './query.ts'

export const useDeployments = () => useQuery('deployments', () => api('get', '/deployments'))
export const useNodes = () => useQuery('nodes', () => api('get', '/nodes'))
export const useServices = () => useQuery('services', () => api('get', '/services'))
export const useModels = () => useQuery('models', () => api('get', '/models'))
export const useEngines = () => useQuery('engines', () => api('get', '/engines'), 0)
export const usePresets = () => useQuery('presets', () => api('get', '/presets'), 0)
export const useSecrets = () => useQuery('secrets', () => api('get', '/secrets'), 0)
export const useSettings = () => useQuery('settings', () => api('get', '/settings'), 0)
export const useProjects = () => useQuery('projects', () => api('get', '/projects'), 30_000)
export const usePools = () => useQuery('pools', () => api('get', '/pools'), 30_000)
export const useVoices = () => useQuery('voices', () => api('get', '/voices'), 30_000)
export const useEngineVersions = (engine: string | null) =>
  useQuery(
    engine === null ? null : `engine-versions/${engine}`,
    () => api('get', '/engines/{engine}/versions', { path: { engine: engine ?? '' } }),
    0,
  )
