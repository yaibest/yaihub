// SPDX-License-Identifier: Apache-2.0
// 设置：定时加密备份。状态在最上面，它是平时来看这一页的原因。
import { useState } from 'react'
import { api } from '../api/client.ts'
import { useSecrets } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { BackupSettings } from '../api/types.ts'
import { formatPlace, parsePlace, placeProblem } from '../lib/backup.ts'
import { bytes, dateTime, duration } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { compact } from '../lib/text.ts'
import { Ago, Btn, Code, Load, Note, Segmented } from '../ui/basic.tsx'
import { act } from '../ui/dialog.tsx'
import { SecretSelect } from '../ui/EnvSettingsForm.tsx'
import { Check, Field, Input } from '../ui/form.tsx'
import { FormPage, FormSection } from '../ui/form-page.tsx'
import { LEVEL_STATUS, NOTE, OK, Status, WARN } from '../ui/status.tsx'
import { saveSettings, type TabProps } from './settingsTab.tsx'

const FAILED = LEVEL_STATUS.serious

export function BackupTab({ current, reload }: TabProps) {
  const [base] = useState(current)
  const saved = base.backup ?? {}
  const allowed = useCan('settings.write')
  const secrets = useSecrets().data ?? []
  const [on, setOn] = useState(Boolean(saved.at))
  const [at, setAt] = useState(saved.at ?? '03:00')
  const [keep, setKeep] = useState(String(saved.publicKey ? (saved.keep ?? 0) : 7))
  const [publicKey, setPublicKey] = useState(saved.publicKey ?? '')
  const [place, setPlace] = useState(() => parsePlace(saved.location))
  const [accessKey, setAccessKey] = useState(saved.accessKey ?? '')
  const [accessSecret, setAccessSecret] = useState(saved.accessSecret ?? '')
  const s3 = place.kind === 's3'
  const next = compact<BackupSettings>({
    at: on ? at : '',
    keep: Number(keep) || undefined,
    publicKey: publicKey.trim(),
    location: formatPlace(place),
    accessKey: s3 ? accessKey.trim() : '',
    accessSecret: s3 ? accessSecret : '',
  })
  const [opened] = useState(() => JSON.stringify(next))
  const dirty = JSON.stringify(next) !== opened
  const problem = !/^\d+$/.test(keep) || Number(keep) > 1000
    ? '保留几份要填 0–1000 的整数。'
    : on && !at
      ? '要填每天几点备份。'
      : on && !publicKey.trim()
        ? '备份里有主密钥，必须加密：要填公钥。'
        : publicKey.trim() && !publicKey.trim().startsWith('age1')
          ? '公钥以 age1 开头。以 AGE-SECRET-KEY 开头的是私钥，不要填到平台里。'
          : placeProblem(place) ?? (s3 && Boolean(accessKey.trim()) !== Boolean(accessSecret) ? '访问密钥和私有密钥要一起填。' : undefined)
  const text = (label: string, key: 'dir' | 'endpoint' | 'bucket' | 'prefix' | 'region', placeholder: string, hint?: string) => (
    <Field label={label} hint={hint}><Input disabled={!allowed} autoComplete="off" placeholder={placeholder} value={place[key]} onChange={(e) => setPlace({ ...place, [key]: e.target.value })} /></Field>
  )
  return (
    <FormPage dirty={dirty} problem={problem} need="settings.write" onSave={() => saveSettings(base, { backup: next }, reload)} onReset={reload}>
      <FormSection title="最近的备份" note="备份里有数据库、主密钥和内部 CA，能恢复出一套新的控制面。不含模型缓存、请求记录和最终用户的统计。">
        <BackupStatus dirty={dirty} ready={Boolean(saved.publicKey)} />
      </FormSection>
      <FormSection title="什么时候备份">
        <Check checked={on} disabled={!allowed} onChange={setOn}>每天自动备份</Check>
        <div className="grid2">
          <Field label="每天几点" hint={`按 ${base.timeZone || 'Asia/Shanghai'} 的时间，在“平台”里改。`}><Input type="time" disabled={!allowed || !on} value={at} onChange={(e) => setAt(e.target.value)} /></Field>
          <Field label="保留最近几份" hint="更早的自动删除；0 表示不自动删除。"><Input type="number" min={0} max={1000} disabled={!allowed} value={keep} onChange={(e) => setKeep(e.target.value)} /></Field>
        </div>
      </FormSection>
      <FormSection title="加密" note="平台只有公钥，自己也解不开做好的备份。">
        <Field label="公钥" hint="在自己的电脑上运行下面的命令，得到一对密钥，把公钥填进来。没有装 yaihub 命令时，看安装指南的“备份与恢复”。">
          <Input className="mono" disabled={!allowed} autoComplete="off" spellCheck={false} placeholder="age1…" value={publicKey} onChange={(e) => setPublicKey(e.target.value)} />
        </Field>
        <div className="mt"><Code text="yaihub backup key -o backup.key" /></div>
        <Note status={WARN}>私钥要存在这台机器以外的地方。丢了私钥，备份就谁也解不开了。</Note>
      </FormSection>
      <FormSection title="存到哪里">
        <Segmented label="存到哪里" disabled={!allowed} value={place.kind} options={[['dir', '控制节点的目录'], ['s3', '对象存储']]} onChange={(kind) => setPlace({ ...place, kind })} />
        {s3 ? (
          <>
            <div className="grid2 mt">
              {text('地址', 'endpoint', 'https://minio.corp:9000', '兼容 S3 的对象存储都可以。用 AWS 时留空。')}
              {text('存储桶', 'bucket', 'yaihub-backup', '要先建好，平台不会建。')}
              {text('前缀', 'prefix', 'prod', '可以不填。')}
              {text('区域', 'region', 'us-east-1')}
              <Field label="访问密钥（Access Key）"><Input disabled={!allowed} autoComplete="off" value={accessKey} onChange={(e) => setAccessKey(e.target.value)} /></Field>
              <SecretSelect label="私有密钥的凭据" empty="不设置" disabled={!allowed} value={accessSecret} type={['opaque']} secrets={secrets} onChange={setAccessSecret} />
            </div>
            <p className="hint">私有密钥先在“凭据”里新建，类型选“其他”。两个都不填时，用控制面的环境变量 YAIHUB_S3_ACCESS_KEY 和 YAIHUB_S3_SECRET_KEY。</p>
          </>
        ) : (
          <>
            <div className="mt">{text('目录', 'dir', '控制面数据目录里的 backups', '留空就用默认的。用容器部署时，这里是容器里的路径，要先挂载进去。')}</div>
            <Note status={WARN}>和控制面在同一台机器上，机器坏了备份也就没了。请挂载别处的存储，或者改用对象存储；有多个控制面时，要用对象存储。</Note>
          </>
        )}
      </FormSection>
    </FormPage>
  )
}

/** 上次成功是什么时候、下一次什么时候。按已保存的设置备份，和下面没保存的修改无关。 */
function BackupStatus({ dirty, ready }: { dirty: boolean; ready: boolean }) {
  const query = useQuery('backup', () => api('get', '/backup'), 5_000)
  return (
    <Load query={query}>
      {(b) => (
        <>
          <div className="row">
            <Status info={b.running ? { ...NOTE, text: '正在备份' } : b.error ? { ...FAILED, text: '最近一次失败了' } : b.lastAt ? { ...OK, text: '正常' } : { ...WARN, text: '还没有备份过' }} />
            <span className="space" />
            <Btn small need="settings.write" disabled={!ready || dirty || b.running} title={dirty ? '先保存，再备份' : !ready ? '先填公钥并保存' : undefined} onClick={() => act(() => api('post', '/backup'), '已开始备份')}>马上备份一次</Btn>
          </div>
          <dl className="facts mt">
            <div><dt>上次成功</dt><dd>{b.lastAt ? <Ago at={b.lastAt} /> : '—'}</dd></div>
            <div><dt>大小</dt><dd>{b.lastAt ? `${bytes(b.lastBytes)}，用了 ${duration(Math.max(1, Math.round(b.lastSeconds ?? 0)))}` : '—'}</dd></div>
            <div><dt>下一次</dt><dd>{b.nextAt ? dateTime(b.nextAt) : '没有打开定时备份'}</dd></div>
          </dl>
          {b.lastName && <p className="hint">文件 <span className="mono break-all">{b.lastName}</span></p>}
          {b.error && !b.running && <Note status={FAILED}><Ago at={b.errorAt} />失败：{b.error}</Note>}
          {b.note && <Note status={WARN}>{b.note}</Note>}
        </>
      )}
    </Load>
  )
}
