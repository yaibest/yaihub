// SPDX-License-Identifier: Apache-2.0
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useDeployments, useNodes, usePools, useSecrets } from '../api/hooks.ts'
import { useFreshQuery, useQuery } from '../api/query.ts'
import type { CheckResult, Device, Node, NodeAction } from '../api/types.ts'
import { useNow } from '../lib/clock.ts'
import { busy, bytes, dateTime, duration, gib, num } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { go, href } from '../lib/router.ts'
import { badPair, fromPairs, toPairs } from '../lib/text.ts'
import { Ago, Btn, Callout, DeploymentName, Empty, Load, Menu, MenuItem, Meter, Note, PageHead, Panel, Tabs } from '../ui/basic.tsx'
import { Check, Field, Input, Select, Textarea } from '../ui/form.tsx'
import { MetricCharts } from '../ui/chart.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { EnvSettingsForm, fromEnvForm, toEnvForm } from '../ui/EnvSettingsForm.tsx'
import { BAD, cacheStatus, deviceStatus, nodeStatus, OK, SKIPPED, Status, WARN } from '../ui/status.tsx'
import { RangeSelect } from './Deployment.tsx'
import { CacheActions, CacheProgress } from './Models.tsx'
import { deviceSummary } from './Nodes.tsx'

const TABS = [['devices', '加速卡'], ['inventory', '盘点'], ['caches', '缓存'], ['checks', '验收与连通性'], ['metrics', '指标'], ['config', '生效配置']] as const

const nodeAct = (name: string, action: NodeAction, done: string, extra: { minutes?: number; image?: string; nodes?: string[] } = {}) =>
  act(() => api('post', '/nodes/{name}/actions', { path: { name }, body: { action, ...extra } }), done)

export function NodePage({ name, tab }: { name: string; tab: string }) {
  const query = useQuery(`node/${name}`, () => api('get', '/nodes/{name}', { path: { name } }))
  const [open, setOpen] = useState<'settings' | 'upgrade'>()
  return (
    <Load query={query}>
      {(n) => {
        const used = n.devices.some(busy)
        const removable = n.drained || (!used && n.state !== 'lost')
        const ask = async (title: string, body: string, action: NodeAction, confirm: string) => {
          if (await confirmDialog({ title, body: <p>{body}</p>, confirm })) await nodeAct(name, action, `${confirm}：已开始`)
        }
        const remove = async () => {
          const ok = await confirmDialog({
            title: `移除节点 ${name}？`,
            body: <p>移除后节点代理的证书作废，不能再连接控制面。机器上的模型缓存文件不会自动删除。</p>,
            confirm: '移除',
            danger: true,
          })
          if (ok && (await act(() => api('delete', '/nodes/{name}', { path: { name } }), '已移除'))) go(href('nodes'))
        }
        return (
          <>
            <PageHead
              crumb={{ to: href('nodes'), text: '节点' }}
              title={<>{n.name}<Status info={nodeStatus(n)} /></>}
              facts={[
                ['资源池', <a key="p" href={href('pools', n.pool ?? 'default')}>{n.pool ?? 'default'}</a>],
                ['数据面地址', n.dataAddress ?? '—'],
                ['加速卡', deviceSummary(n)],
                ['驱动', `${n.inventory?.driverVersion ?? '—'} · CUDA ${n.inventory?.maxCuda ?? '—'}`],
                ['节点代理', n.agentVersion ?? '—'],
                ['心跳', <Ago key="s" at={n.lastSeen} />],
                ['标签', Object.entries(n.labels ?? {}).map(([k, v]) => `${k}=${v}`).join('、') || '无'],
              ]}
            >
              {n.cordoned
                ? <Btn need="node.operate" onClick={() => nodeAct(name, 'uncordon', '已结束封锁')}>结束封锁</Btn>
                : <Btn need="node.operate" onClick={() => nodeAct(name, 'cordon', '已封锁，不再接收新副本')}>封锁</Btn>}
              <Btn need="node.operate" disabled={n.draining || n.state === 'lost'} onClick={() => ask(`排空 ${name}？`, '副本会逐个迁到其他节点，每个都先在别处就绪，再停这里的。节点同时被封锁。', 'drain', '排空')}>排空</Btn>
              {n.state === 'maintenance'
                ? <Btn need="node.operate" onClick={() => nodeAct(name, 'resume', '已结束维护')}>结束维护</Btn>
                : <Btn need="node.operate" disabled={n.state === 'lost'} onClick={() => ask(`让 ${name} 进入维护？`, '节点代理会暂停调和，方便升级驱动或重启机器。上面的副本不会自动迁走，建议先排空。', 'maintenance', '进入维护')}>进入维护</Btn>}
              <Menu label="更多">
                <MenuItem need="node.settings" onClick={() => setOpen('settings')}>节点设置</MenuItem>
                <MenuItem need="node.upgrade" onClick={() => setOpen('upgrade')}>升级节点代理</MenuItem>
                <MenuItem need="node.operate" disabled={n.state === 'lost'} title="从备份恢复控制面后，清理备份之后留下的容器" onClick={() => ask(`清理 ${name} 上的旧容器？`, '只清理恢复备份之前留下、已经不属于任何部署的容器。事件里列出了它们。', 'clean_orphans', '清理')}>清理旧容器</MenuItem>
                <MenuItem need="node.remove" danger disabled={!removable} title={removable ? undefined : '必须先排空'} onClick={remove}>移除节点</MenuItem>
              </Menu>
            </PageHead>
            {n.busy && <Callout title="正在执行操作" ><p>{n.busy}</p></Callout>}
            {n.state === 'lost' && <LostCard node={n} />}
            {n.inventory?.dockerInsecure && <Callout tone="warn" title="Docker 开放了未加密的远程端口"><p>任何能访问这个端口的人都能控制这台机器。请关闭它，或启用 TLS。</p></Callout>}
            <Tabs current={tab} items={TABS.map(([key, text]) => [key, text, href('nodes', name, key)])} />
            {tab === 'devices' && <Devices node={n} />}
            {tab === 'inventory' && <InventoryView node={n} />}
            {tab === 'caches' && <Caches node={n} />}
            {tab === 'checks' && <Checks node={n} />}
            {tab === 'metrics' && <NodeMetrics name={name} />}
            {tab === 'config' && <EffectiveConfig name={name} />}
            {open === 'settings' && <NodeSettingsDialog name={name} onClose={() => setOpen(undefined)} />}
            {open === 'upgrade' && <UpgradeDialog node={n} onClose={() => setOpen(undefined)} />}
          </>
        )
      }}
    </Load>
  )
}

/** 失联：多久后迁移，可以立即迁移，也可以再等。 */
export function LostCard({ node }: { node: Node }) {
  const now = useNow()
  const lost = node.lastSeen ? (now - Date.parse(node.lastSeen)) / 1000 : undefined
  const left = node.migrateAt ? (Date.parse(node.migrateAt) - now) / 1000 : undefined
  const replicas = new Set(node.devices.map((d) => d.replica).filter(Boolean)).size
  return (
    <Callout tone="warn" status={nodeStatus(node)} title={`节点失联${lost === undefined ? '' : ` ${duration(lost)}`}`}>
      <p>
        最后心跳 {dateTime(node.lastSeen)}。网关已停止向它转发请求。
        {replicas === 0 ? ' 上面没有副本，不需要迁移。' : left === undefined ? ` 上面有 ${replicas} 个副本。`
          : left > 0 ? <> 如果其他节点有空闲资源，上面的 {replicas} 个副本将在 <b role="timer">{duration(left)}</b>后迁移。</> : ` 正在把上面的 ${replicas} 个副本迁到其他节点。`}
        {' '}节点恢复后，还没迁移的副本会保留原位。
      </p>
      {replicas > 0 && (
        <div className="row mt">
          {(left === undefined || left > 0) && <Btn small need="node.operate" onClick={() => nodeAct(node.name, 'migrate', '开始迁移')}>立即迁移</Btn>}
          <Btn small kind="ghost" need="node.operate" onClick={() => nodeAct(node.name, 'wait', '迁移已推迟 10 分钟', { minutes: 10 })}>再等 10 分钟</Btn>
        </div>
      )}
    </Callout>
  )
}

function Devices({ node }: { node: Node }) {
  const deployments = useDeployments().data ?? []
  const [marking, setMarking] = useState<Device>()
  const lost = node.state === 'lost'
  const recover = async (d: Device) => {
    const ok = await confirmDialog({ title: `恢复卡 ${d.index}？`, body: <p>请先确认硬件已经处理好。恢复后，这张卡会重新接收副本。</p>, confirm: '恢复' })
    if (ok) await act(() => api('post', '/nodes/{name}/devices/{uuid}/actions', { path: { name: node.name, uuid: d.uuid }, body: { action: 'recover' } }), '已恢复')
  }
  return (
    <Panel flush>
      {node.devices.length === 0 ? <Empty>没有检测到加速卡</Empty> : (
        <div className="data-table">
          <table>
            <thead><tr><th>卡</th><th>健康</th><th>显存</th><th className="num">利用率</th><th className="num">温度</th><th className="num">功耗</th><th>副本</th><th /></tr></thead>
            <tbody>
              {node.devices.map((d) => {
                const faulty = d.health === 'faulty' || d.manualFault
                return (
                  <tr key={d.uuid}>
                    <td><span className="strong nowrap">卡 {d.index}</span><div className="small muted nowrap">{d.model}</div></td>
                    <td><Status info={deviceStatus(d)} />{d.healthReason && <div className="small muted">{d.healthReason}</div>}{d.manualFault && <div className="small muted">处理后需手动恢复</div>}</td>
                    <td>{lost ? <span className="muted">未知</span> : <div className="row tight"><Meter value={(d.memoryUsedBytes ?? 0) / d.memoryBytes} width={120} label="显存占用" /><span className="small num">{gib(d.memoryUsedBytes)} / {gib(d.memoryBytes)}</span></div>}{!lost && (d.otherMemoryBytes ?? 0) > 0 && <div className="small muted">其中平台外占用 {gib(d.otherMemoryBytes)}</div>}</td>
                    <td className="num">{lost || d.utilization === undefined ? '—' : `${num(d.utilization)}%`}</td>
                    <td className="num">{lost || d.temperature === undefined ? '—' : `${num(d.temperature)}°C`}</td>
                    <td className="num">{lost || d.powerWatts === undefined ? '—' : `${num(d.powerWatts)} W`}</td>
                    <td>{d.deployment ? <DeploymentName name={d.deployment} color={deployments.find((x) => x.name === d.deployment)?.color} /> : <span className="muted">{d.hidden ? '其他项目在用' : '空闲'}</span>}</td>
                    <td><div className="row tight end">{faulty
                      ? <Btn small need="device.mark" onClick={() => recover(d)}>恢复</Btn>
                      : <Btn small kind="ghost" need="device.mark" onClick={() => setMarking(d)}>标记故障</Btn>}</div></td>
                  </tr>
                )
              })}
            </tbody>
          </table>
        </div>
      )}
      {marking && <FaultDialog node={node.name} device={marking} onClose={() => setMarking(undefined)} />}
    </Panel>
  )
}

function FaultDialog({ node, device, onClose }: { node: string; device: Device; onClose: () => void }) {
  const [reason, setReason] = useState('')
  const save = async () => {
    const ok = await act(() => api('post', '/nodes/{name}/devices/{uuid}/actions', { path: { name: node, uuid: device.uuid }, body: { action: 'fault', reason: reason.trim() || undefined } }), '已标记为故障')
    if (ok) onClose()
  }
  return (
    <Modal title={`把卡 ${device.index} 标记为故障？`} size="sm" onClose={onClose}>
      <p className="mt">这张卡不再分配给任何副本{device.deployment ? `，上面的 ${device.deployment} 副本会立即迁走` : ''}，直到手动恢复。</p>
      <Field label="原因（可选）"><Input value={reason} onChange={(e) => setReason(e.target.value)} placeholder="例如：风扇异响，已报修" /></Field>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="danger" need="device.mark" onClick={save}>标记故障</Btn></ModalFoot>
    </Modal>
  )
}

const LINKS = { nvlink: 'NVLink', switch: '同交换芯片', host: '同 CPU', system: '跨 CPU' } as const

function InventoryView({ node }: { node: Node }) {
  const v = node.inventory
  if (!v) return <Panel><Empty>还没有盘点数据</Empty></Panel>
  const label = (uuid: string) => node.devices.find((d) => d.uuid === uuid)?.index
  const link = (a: Device, b: Device) => v.deviceLinks?.find((l) => (l.a === a.uuid && l.b === b.uuid) || (l.a === b.uuid && l.b === a.uuid))
  const known = (v.deviceLinks ?? []).some((l) => label(l.a) !== undefined)
  return (
    <>
      <div className="cols even">
        <Panel title="机器与软件">
          <dl className="facts">
            {([
              ['主机名', v.hostname], ['CPU', v.cpuModel], ['CPU 核数', v.cpuCores], ['内存', v.memoryBytes === undefined ? undefined : gib(v.memoryBytes)],
              ['系统', v.os], ['内核', v.kernel], ['架构', v.arch], ['Docker', v.dockerVersion], ['Container Toolkit', v.toolkitVersion],
              ['Fabric Manager', v.fabricManager], ['驱动', v.driverVersion], ['最高 CUDA', v.maxCuda],
              ['时间偏差', v.clockSkewMs === undefined ? undefined : `${v.clockSkewMs} ms`],
            ] as const).map(([k, value]) => <div key={k}><dt>{k}</dt><dd>{value ?? '—'}</dd></div>)}
          </dl>
        </Panel>
        <Panel title="模型缓存磁盘">
          {v.disk ? (
            <>
              <Meter value={1 - v.disk.freeBytes / v.disk.totalBytes} label="磁盘占用" />
              <p className="mt">剩余 {bytes(v.disk.freeBytes)}，共 {bytes(v.disk.totalBytes)}</p>
              <p className="small muted">{v.disk.path} · {v.disk.fsType ?? '文件系统未知'}{v.disk.readMBps ? ` · 顺序读 ${num(v.disk.readMBps)} MB/秒` : ' · 读取速度未验收'}</p>
            </>
          ) : <Empty>没有磁盘数据</Empty>}
        </Panel>
      </div>
      <div className="cols even">
        <Panel title="网卡">
          <div className="data-table"><table>
            <thead><tr><th>名称</th><th>地址</th><th>类型</th><th className="num">速率</th><th className="num">NUMA</th></tr></thead>
            <tbody>{(v.nics ?? []).map((nic) => (
              <tr key={nic.name}><td className="mono small">{nic.name}{nic.rdmaDevice && <div className="muted">{nic.rdmaDevice}</div>}</td><td className="small">{nic.addresses?.join('、')}</td><td className="small">{{ ethernet: '以太网', infiniband: 'InfiniBand', roce: 'RoCE' }[nic.type ?? 'ethernet']}</td><td className="num">{nic.link === 'down' ? '未连通' : nic.speedMbps ? `${num(nic.speedMbps / 1000)} Gb/秒` : '—'}</td><td className="num">{nic.numaNode ?? '—'}</td></tr>
            ))}</tbody>
          </table></div>
        </Panel>
        <Panel title="NUMA">
          {(v.numaNodes ?? []).map((x) => (
            <div className="item" key={x.id}><span>NUMA {x.id}&emsp;<span className="muted">CPU {x.cpus} · {gib(x.memoryBytes)}</span></span><span className="small muted">卡 {node.devices.filter((d) => d.numaNode === x.id).map((d) => d.index).join('、') || '无'}</span></div>
          ))}
          {!v.numaNodes?.length && <Empty>没有 NUMA 数据</Empty>}
        </Panel>
      </div>
      {known && node.devices.length > 1 && (
        <Panel title="卡与卡之间的连接" note="调度时优先选连接最快的一组卡">
          <div className="data-table"><table>
            <thead><tr><th />{node.devices.map((d) => <th key={d.uuid}>卡 {d.index}</th>)}</tr></thead>
            <tbody>{node.devices.map((a) => (
              <tr key={a.uuid}><td className="strong nowrap">卡 {a.index}</td>{node.devices.map((b) => { const l = link(a, b); return <td key={b.uuid} className="small nowrap">{a.uuid === b.uuid ? <span className="muted">—</span> : l ? LINKS[l.type] : '未知'}</td> })}</tr>
            ))}</tbody>
          </table></div>
        </Panel>
      )}
    </>
  )
}

function Caches({ node }: { node: Node }) {
  const disk = node.inventory?.disk
  const caches = node.caches ?? []
  return (
    <>
      <Panel title="模型缓存" note={disk && `磁盘剩余 ${bytes(disk.freeBytes)}，共 ${bytes(disk.totalBytes)}`}>
        {disk && <Meter value={1 - disk.freeBytes / disk.totalBytes} label="磁盘占用" />}
        {caches.length === 0 ? <Empty>没有模型缓存</Empty> : (
          <div className="data-table"><table>
            <thead><tr><th>模型</th><th className="num">大小</th><th>用途</th><th>进度与校验</th><th /></tr></thead>
            <tbody>{caches.map((c) => (
              <tr key={c.modelId}><td><a className="entity" href={href('models', c.modelId)}>{c.modelName ?? c.modelId}</a></td><td className="num">{bytes(c.sizeBytes)}</td><td><Status info={cacheStatus(c)} /></td><td><CacheProgress cache={c} /></td><td><CacheActions cache={c} name={c.modelName ?? c.modelId} /></td></tr>
            ))}</tbody>
          </table></div>
        )}
        <p className="hint">超过高水位时，按最久未使用的顺序清理“未使用”的缓存；使用中、热备和固定的不会被清理。</p>
      </Panel>
      <Panel title="引擎镜像">
        {node.images?.length ? node.images.map((i) => (
          <div className="item" key={i.ref}><span className="mono small" >{i.ref}</span><span className="small muted">{i.inUse ? '使用中' : <>最近使用 <Ago at={i.lastUsedAt} /></>} · {bytes(i.sizeBytes)}</span></div>
        )) : <Empty>没有引擎镜像</Empty>}
      </Panel>
    </>
  )
}

export function Results({ items }: { items: readonly CheckResult[] }) {
  return items.map((c, i) => (
    <div className="item" key={`${c.name}/${c.target ?? ''}/${i}`}>
      <div className="min-w-0 flex-[1_1_260px]">
        <b className="strong">{c.name}</b>{c.target && <span className="muted"> → {c.target}</span>}
        <div className="small muted">{c.message}</div>
        {!c.ok && !c.skipped && c.fix && <Note status={WARN}>{c.fix}</Note>}
      </div>
      <span className="row tight">{c.value !== undefined && <span className="num">{num(c.value, 1)} {c.unit}</span>}<Status info={c.skipped ? SKIPPED : c.ok ? OK : BAD} /></span>
    </div>
  ))
}

function Checks({ node }: { node: Node }) {
  const taken = node.devices.some(busy) && node.state !== 'maintenance'
  const [testing, setTesting] = useState(false)
  const offline = node.state === 'lost'
  return (
    <div className="cols even">
      <Panel title="验收" note={node.acceptanceAt ? <>基线来自 <Ago at={node.acceptanceAt} /></> : undefined} actions={<>
        <Btn small need="node.operate" disabled={taken || offline} title={taken ? '验收会占用加速卡，只能在空闲或维护中的节点上运行' : undefined} onClick={async () => {
          if (await confirmDialog({ title: '运行验收？', body: <p>会测试加速卡健康、单机多卡通信、磁盘和网络，期间占用全部加速卡。结果保存为这台节点的基线。</p>, confirm: '开始验收' })) await nodeAct(node.name, 'acceptance', '验收已开始')
        }}>运行验收</Btn>
        <Btn small need="node.operate" disabled={taken || offline} title={taken ? '测试会占用加速卡，先排空节点' : undefined} onClick={() => setTesting(true)}>多机通信测试</Btn>
      </>}>
        {node.acceptance?.length ? <Results items={node.acceptance} /> : <Empty>还没有验收过。加入生产使用前建议跑一次。</Empty>}
        {taken && <p className="hint">节点上有副本在运行，先排空或进入维护才能验收和测试多机通信。</p>}
        {testing && <CommTestDialog node={node} onClose={() => setTesting(false)} />}
      </Panel>
      <Panel title="连通性" note={node.connectivityAt ? <><Ago at={node.connectivityAt} />检查</> : undefined} actions={
        <Btn small need="node.check" disabled={offline} onClick={() => nodeAct(node.name, 'connectivity', '开始检查')}>重新检查</Btn>
      }>
        {node.connectivity?.length ? <Results items={node.connectivity} /> : <Empty>还没有检查过</Empty>}
      </Panel>
    </div>
  )
}

/** 几台节点一起跑通信测试，结果写进每台节点的验收基线。 */
function CommTestDialog({ node, onClose }: { node: Node; onClose: () => void }) {
  const others = (useNodes().data ?? []).filter((n) => n.name !== node.name)
  const [chosen, setChosen] = useState<string[]>([])
  const blocked = (n: Node) => (n.state === 'lost' ? '失联' : n.state !== 'maintenance' && n.devices.some(busy) ? '还有副本，先排空' : n.busy)
  return (
    <Modal title="多机通信测试" size="sm" onClose={onClose}>
      <p className="mt">测试 {node.name} 和下面选中的节点之间的多卡通信带宽，期间占用这些节点的全部加速卡。</p>
      <div className="inset">
        {others.map((n) => {
          const why = blocked(n)
          return <Check key={n.name} disabled={Boolean(why)} checked={chosen.includes(n.name)} onChange={(on) => setChosen(on ? [...chosen, n.name] : chosen.filter((x) => x !== n.name))}>{n.name} <span className="muted">{why ?? deviceSummary(n)}</span></Check>
        })}
        {others.length === 0 && <Empty>没有其他节点</Empty>}
      </div>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="node.operate" disabled={chosen.length === 0} onClick={async () => { if (await nodeAct(node.name, 'comm_test', '测试已开始', { nodes: chosen })) onClose() }}>开始测试</Btn></ModalFoot>
    </Modal>
  )
}

function NodeMetrics({ name }: { name: string }) {
  const [minutes, setMinutes] = useState(60)
  const query = useQuery(`node-metrics/${name}/${minutes}`, () => api('get', '/nodes/{name}/metrics', { path: { name }, query: { minutes } }), 15_000)
  return (
    <>
      <div className="row end"><RangeSelect value={minutes} onChange={setMinutes} /></div>
      <Load query={query}>{(series) => <MetricCharts series={series} />}</Load>
    </>
  )
}

const LAYERS: Record<string, string> = { default: '默认值', global: '全局', pool: '资源池', node: '节点', deployment: '部署' }

function EffectiveConfig({ name }: { name: string }) {
  const deployments = useDeployments().data ?? []
  const [deployment, setDeployment] = useState('')
  const query = useQuery(
    `effective/${name}/${deployment}`,
    () => api('get', '/nodes/{name}/effective-config', { path: { name }, query: { deployment: deployment || undefined } }),
    0,
  )
  return (
    <Panel title="生效配置" note="全局 → 资源池 → 节点 → 部署，后面的覆盖前面的" actions={
      <Select aria-label="叠加部署的配置" className="w-auto max-w-full" value={deployment} onChange={(e) => setDeployment(e.target.value)}>
        <option value="">不叠加部署</option>{deployments.map((d) => <option key={d.name}>{d.name}</option>)}
      </Select>
    }>
      <Load query={query}>
        {(items) => (
          <div className="data-table"><table>
            <thead><tr><th>配置项</th><th>生效的值</th><th>来源</th></tr></thead>
            <tbody>{items.map((s) => <tr key={s.key}><td className="mono small">{s.key}</td><td className="mono small" >{s.value || '—'}</td><td><span className="tag">{LAYERS[s.source] ?? s.source}</span></td></tr>)}</tbody>
          </table></div>
        )}
      </Load>
    </Panel>
  )
}

function NodeSettingsDialog({ name, onClose }: { name: string; onClose: () => void }) {
  const { query, generation, reload } = useFreshQuery(`node/${name}`, () => api('get', '/nodes/{name}', { path: { name } }))
  return (
    <Modal title={`${name} 的设置`} size="lg" onClose={onClose}>
      <div className="mt"><Load query={query}>{(node) => <NodeSettings key={generation} node={node} onReload={reload} onClose={onClose} />}</Load></div>
    </Modal>
  )
}

function NodeSettings({ node: current, onReload, onClose }: { node: Node; onReload: () => void; onClose: () => void }) {
  const [node] = useState(current)
  const secrets = useSecrets().data ?? []
  const allowed = useCan('node.settings')
  const [labels, setLabels] = useState(fromPairs(node.labels))
  const [address, setAddress] = useState(node.dataAddress ?? '')
  const pools = usePools().data ?? []
  const [pool, setPool] = useState(node.pool ?? 'default')
  const [form, setForm] = useState(() => toEnvForm(node.settings))
  const bad = badPair(labels) ?? badPair(form.env) ?? badPair(form.rewrites)
  const save = async () => {
    const ok = await act(
      () => api('put', '/nodes/{name}', { path: { name: node.name }, body: { version: node.version, pool, labels: toPairs(labels), dataAddress: address.trim() || undefined, settings: fromEnvForm(form) } }),
      '已保存',
      onReload,
    )
    if (ok) onClose()
  }
  return (
    <>
      <Field label="资源池" hint="改了以后，已在运行的副本不会被停掉，只影响之后的放置。"><Select value={pool} disabled={!allowed} onChange={(e) => setPool(e.target.value)}>{!pools.some((p) => p.name === pool) && <option>{pool}</option>}{pools.map((p) => <option key={p.name}>{p.name}</option>)}</Select></Field>
      <p className="hint">下面留空的项沿用资源池和全局设置。</p>
      <Field label="标签（每行一个 键=值）"><Textarea value={labels} disabled={!allowed} onChange={(e) => setLabels(e.target.value)} placeholder="zone=a" /></Field>
      <Field label="数据面地址" hint="网关通过这个地址访问副本。"><Input value={address} disabled={!allowed} onChange={(e) => setAddress(e.target.value)} /></Field>
      <div className="mt"><EnvSettingsForm level="node" form={form} onChange={setForm} secrets={secrets} disabled={!allowed} /></div>
      {bad && <Note status={WARN}>“{bad}”应写成“键=值”。</Note>}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="node.settings" disabled={Boolean(bad)} onClick={save}>保存</Btn></ModalFoot>
    </>
  )
}

function UpgradeDialog({ node, onClose }: { node: Node; onClose: () => void }) {
  const [image, setImage] = useState('')
  return (
    <Modal title="升级节点代理" size="sm" onClose={onClose}>
      <p className="mt">当前版本 {node.agentVersion ?? '未知'}。新节点代理会接管现有的引擎容器，引擎不重启，推理不中断。</p>
      <Field label="新镜像"><Input value={image} onChange={(e) => setImage(e.target.value)} placeholder="ghcr.io/yaibest/yaihub-node:0.2.0" /></Field>
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="node.operate" disabled={!image.trim()} onClick={async () => { if (await nodeAct(node.name, 'upgrade', '开始升级', { image: image.trim() })) onClose() }}>升级</Btn></ModalFoot>
    </Modal>
  )
}
