// SPDX-License-Identifier: Apache-2.0
// 环境配置表单，全局设置、资源池和节点设置共用。留空表示沿用上一层。
import type { EnvSettings, Secret } from '../api/types.ts'
import { compact, fromLines, fromPairs, toLines, toPairs } from '../lib/text.ts'
import { FormSection } from './form-page.tsx'
import { Check, Field, FieldGroup, Input, Select, Textarea } from './form.tsx'

export interface EnvForm {
  hfEndpoint: string
  hfToken: string
  msEndpoint: string
  msToken: string
  sharedDirs: string
  httpProxy: string
  httpsProxy: string
  noProxy: string
  caSecret: string
  high: string
  low: string
  standby: string
  limit: string
  allowHosts: string
  replicaPorts: string
  distPorts: string
  commInterface: string
  rdma: '' | 'on' | 'off'
  rdmaDevices: string
  gidIndex: string
  commTestImage: string
  env: string
  registrySecrets: string[]
  rewrites: string
  pipIndex: string
  offline: boolean
}
const text = (value: string | number | null | undefined) => (value === undefined || value === null ? '' : String(value))
const optional = (value: string) => (value.trim() === '' ? undefined : Number(value))

export const toEnvForm = (s: EnvSettings = {}): EnvForm => ({
  hfEndpoint: text(s.huggingface?.endpoint),
  hfToken: text(s.huggingface?.tokenSecret),
  msEndpoint: text(s.modelscope?.endpoint),
  msToken: text(s.modelscope?.tokenSecret),
  sharedDirs: fromLines(s.sharedDirs),
  httpProxy: text(s.httpProxy),
  httpsProxy: text(s.httpsProxy),
  noProxy: text(s.noProxy),
  caSecret: text(s.caSecret),
  high: text(s.cacheHighWatermark),
  low: text(s.cacheLowWatermark),
  standby: text(s.standbyCaches),
  limit: text(s.downloadLimitMBps),
  allowHosts: fromLines(s.downloadAllowHosts),
  replicaPorts: text(s.replicaPorts),
  distPorts: text(s.distPorts),
  commInterface: text(s.commInterface),
  rdma: s.rdma?.enabled === undefined || s.rdma.enabled === null ? '' : s.rdma.enabled ? 'on' : 'off',
  rdmaDevices: fromLines(s.rdma?.devices),
  gidIndex: text(s.rdma?.gidIndex),
  commTestImage: text(s.commTestImage),
  env: fromPairs(s.env),
  registrySecrets: s.registrySecrets ?? [],
  rewrites: fromPairs(Object.fromEntries((s.imageRewrites ?? []).map((r) => [r.from, r.to]))),
  pipIndex: text(s.pipIndex),
  offline: s.offline ?? false,
})

export const fromEnvForm = (f: EnvForm): EnvSettings =>
  compact<EnvSettings>({
    huggingface: { endpoint: f.hfEndpoint.trim(), tokenSecret: f.hfToken },
    modelscope: { endpoint: f.msEndpoint.trim(), tokenSecret: f.msToken },
    sharedDirs: toLines(f.sharedDirs),
    httpProxy: f.httpProxy.trim(),
    httpsProxy: f.httpsProxy.trim(),
    noProxy: f.noProxy.trim(),
    caSecret: f.caSecret,
    cacheHighWatermark: optional(f.high),
    cacheLowWatermark: optional(f.low),
    standbyCaches: optional(f.standby),
    downloadLimitMBps: optional(f.limit),
    downloadAllowHosts: toLines(f.allowHosts),
    replicaPorts: f.replicaPorts.trim(),
    distPorts: f.distPorts.trim(),
    commInterface: f.commInterface.trim(),
    rdma: { enabled: f.rdma === '' ? undefined : f.rdma === 'on', devices: toLines(f.rdmaDevices), gidIndex: optional(f.gidIndex) },
    commTestImage: f.commTestImage.trim(),
    env: toPairs(f.env),
    registrySecrets: f.registrySecrets,
    imageRewrites: Object.entries(toPairs(f.rewrites)).map(([from, to]) => ({ from, to })),
    pipIndex: f.pipIndex.trim(),
    offline: f.offline || undefined,
  })

type TextKey = { [K in keyof EnvForm]: EnvForm[K] extends string ? K : never }[keyof EnvForm]

export function SecretSelect({ value, type, secrets, onChange, disabled, label, empty = '不设置' }: {
  value: string
  type: Secret['type'][]
  secrets: readonly Secret[]
  onChange: (value: string) => void
  disabled?: boolean
  label: string
  empty?: string
}) {
  const options = secrets.filter((s) => type.includes(s.type)).map((s) => s.name)
  if (value && !options.includes(value)) options.push(value)
  return (
    <Field label={label}>
      <Select value={value} disabled={disabled} onChange={(e) => onChange(e.target.value)}>
        <option value="">{empty}</option>
        {options.map((name) => <option key={name}>{name}</option>)}
      </Select>
    </Field>
  )
}

export function EnvSettingsForm({ form, onChange, secrets, disabled, level }: {
  form: EnvForm
  onChange: (form: EnvForm) => void
  secrets: readonly Secret[]
  disabled?: boolean
  level: 'global' | 'pool' | 'node'
}) {
  const inherit = level === 'global' ? undefined : level === 'pool' ? '沿用全局' : '沿用资源池和全局'
  const input = (label: string, key: TextKey, placeholder = '', number = false) => (
    <Field label={label}>
      <Input disabled={disabled} type={number ? 'number' : 'text'} min={number ? 0 : undefined} placeholder={placeholder} value={form[key]} onChange={(e) => onChange({ ...form, [key]: e.target.value })} />
    </Field>
  )
  const area = (label: string, key: TextKey, placeholder: string) => (
    <Field label={label}><Textarea disabled={disabled} placeholder={placeholder} value={form[key]} onChange={(e) => onChange({ ...form, [key]: e.target.value })} /></Field>
  )
  const secret = (label: string, key: 'hfToken' | 'msToken' | 'caSecret', type: Secret['type']) => (
    <SecretSelect label={label} empty={inherit} disabled={disabled} value={form[key]} type={[type]} secrets={secrets} onChange={(value) => onChange({ ...form, [key]: value })} />
  )
  const registries = [...new Set([...secrets.filter((s) => s.type === 'registry').map((s) => s.name), ...form.registrySecrets])]
  return (
    <>
      <FormSection title="模型源" note="使用第三方镜像站时，只能用它自己提供的 sha256 校验，无法证明文件和官方一致。">
        <div className="grid2">
          {input('Hugging Face 镜像站', 'hfEndpoint', inherit ?? 'https://huggingface.co')}
          {secret('Hugging Face 访问令牌', 'hfToken', 'token')}
          {input('ModelScope 镜像站', 'msEndpoint', inherit ?? 'https://modelscope.cn')}
          {secret('ModelScope 访问令牌', 'msToken', 'token')}
        </div>
        {area('共享目录（每行一个绝对路径）', 'sharedDirs', '/mnt/models')}
      </FormSection>
      <FormSection title="镜像仓库">
        {area('镜像地址改写（每行一个 原地址=新地址）', 'rewrites', 'docker.io/vllm=harbor.corp/vllm')}
        <FieldGroup label="镜像仓库凭据">
          {registries.map((name) => (
            <Check key={name} disabled={disabled} checked={form.registrySecrets.includes(name)} onChange={(on) => onChange({ ...form, registrySecrets: on ? [...form.registrySecrets, name] : form.registrySecrets.filter((x) => x !== name) })}>{name}</Check>
          ))}
          {registries.length === 0 && <p className="hint">还没有“镜像仓库”类型的凭据</p>}
        </FieldGroup>
      </FormSection>
      <FormSection title="网络" note={level === 'global' ? '代理和内部 CA 除了用来下载模型、拉镜像，控制面访问外网、网关访问外部来源时也用。' : undefined}>
        <div className="grid2">
          {input('HTTP 代理', 'httpProxy', inherit ?? 'http://proxy.corp:3128')}
          {input('HTTPS 代理', 'httpsProxy', inherit ?? 'http://proxy.corp:3128')}
          {input('不走代理的地址', 'noProxy', inherit ?? '10.0.0.0/8,.corp')}
          {secret('内部 CA 证书', 'caSecret', 'ca')}
          {input('副本推理端口', 'replicaPorts', inherit ?? '20000-24999')}
          {input('副本分布式通信端口', 'distPorts', inherit ?? '25000-29999')}
        </div>
      </FormSection>
      <FormSection title="多机通信" note="只影响跨节点的副本。">
        <div className="grid2">
          {input('通信网卡名', 'commInterface', inherit ?? '默认用数据面地址所在的网卡')}
          <Field label="RDMA">
            <Select disabled={disabled} value={form.rdma} onChange={(e) => onChange({ ...form, rdma: e.target.value as EnvForm['rdma'] })}>
              <option value="">{inherit ?? '有 RDMA 网卡就用'}</option><option value="on">打开</option><option value="off">关闭</option>
            </Select>
          </Field>
          {input('RoCE 的 GID 编号', 'gidIndex', inherit ?? '由通信库选择', true)}
          {input('验收时测试通信的镜像', 'commTestImage', inherit ?? '沿用内置镜像')}
        </div>
        {area('RDMA 设备名（每行一个，留空为全部）', 'rdmaDevices', 'mlx5_0')}
      </FormSection>
      <FormSection title="下载与模型缓存">
        <div className="grid2">
          {input('下载限速（MB/秒，0 为不限）', 'limit', inherit ?? '0', true)}
          {input('热备缓存份数', 'standby', inherit ?? '1', true)}
          {input('磁盘高水位（%）', 'high', inherit ?? '85', true)}
          {input('磁盘低水位（%）', 'low', inherit ?? '75', true)}
        </div>
        {area('额外允许的下载域名（每行一个）', 'allowHosts', 'cdn-lfs.example.com')}
      </FormSection>
      <FormSection title="引擎容器">
        {area('默认环境变量（每行一个 名字=值）', 'env', 'TZ=Asia/Shanghai')}
        {input('Python 包的安装源', 'pipIndex', inherit ?? 'https://pypi.org/simple')}
        <Check disabled={disabled} checked={form.offline} onChange={(offline) => onChange({ ...form, offline })}>离线运行：引擎容器不尝试联网取文件</Check>
      </FormSection>
    </>
  )
}
