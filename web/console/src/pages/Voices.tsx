// SPDX-License-Identifier: Apache-2.0
// 音色：上传用于声音克隆的参考音频。声音属于个人信息，必须写明授权。
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { api, send, buildUrl, saveBlob, upload } from '../api/client.ts'
import { useServices, useVoices } from '../api/hooks.ts'
import { useQuery } from '../api/query.ts'
import type { Voice } from '../api/types.ts'
import { bytes, num } from '../lib/format.ts'
import { useCan } from '../lib/permissions.ts'
import { Ago, Btn, Empty, Load, MenuItem, Note, PageHead, RowMenu } from '../ui/basic.tsx'
import { Check, Field, FieldGroup, Input, Search, Toolbar, useSearch } from '../ui/form.tsx'
import { act, confirmDialog, Modal, ModalFoot } from '../ui/dialog.tsx'
import { ProjectField, ProjectFilter, useDefaultProject, useProjectScope } from '../ui/project.tsx'
import { WARN } from '../ui/status.tsx'
import { ListTable } from '../ui/table.tsx'

const MAX_BYTES = 10 * 1024 * 1024

export function VoicesPage() {
  const query = useVoices()
  const { many, filter } = useProjectScope()
  const match = useSearch()
  const [open, setOpen] = useState<{ create?: boolean; replace?: Voice; view?: string }>({})
  const close = () => setOpen({})
  const remove = async (v: Voice) => {
    const ok = await confirmDialog({ title: `删除音色 ${v.name}？`, body: <p>参考音频会立即删除，不能恢复；再用这个音色的请求会失败。使用记录会保留，用于追溯。</p>, confirm: '删除', danger: true })
    if (ok) await act(() => api('delete', '/voices/{name}', { path: { name: v.name } }), '已删除')
  }
  return (
    <>
      <PageHead title="音色" sub={<>上传一段参考音频，语音合成时在 <code>voice</code> 字段里填它的名字。音频加密保存，每次使用和下载都有记录。</>}>
        <Btn kind="primary" icon={Plus} need="voice.write" onClick={() => setOpen({ create: true })}>上传音色</Btn>
      </PageHead>
      <Toolbar><Search label="搜索名字、说明、授权" /><ProjectFilter /></Toolbar>
      <Load query={query}>
        {(items) => (
          <ListTable items={filter(items).filter((v) => match(v.name, v.description, v.consent))} unit="个音色" empty={items.length ? '没有符合条件的音色' : '还没有音色。引擎自带的音色不用上传，可以直接使用。'} head={<tr><th>名字</th>{many && <th>项目</th>}<th>授权说明</th><th>可用于</th><th className="num">大小</th><th>最近使用</th><th className="num">使用次数</th><th>上传</th><th className="actions"><span className="sr-only">操作</span></th></tr>}>
            {(v) => (
              <tr key={v.name}>
                <td><b>{v.name}</b><div className="small muted">{v.description}</div></td>
                {many && <td className="small">{v.project}</td>}
                <td className="wrap">{v.consent}</td>
                <td className="small">{v.services?.join('、') || '全部服务'}</td>
                <td className="num">{bytes(v.sizeBytes)}</td>
                <td className="small nowrap">{v.lastUsedAt ? <Ago at={v.lastUsedAt} /> : <span className="muted">从未使用</span>}</td>
                <td className="num">{num(v.requests ?? 0)}</td>
                <td className="small muted nowrap"><Ago at={v.createdAt} /><div>{v.uploadedBy}</div></td>
                <td className="actions">
                  <RowMenu name={v.name}>
                    <MenuItem onClick={() => setOpen({ view: v.name })}>详情</MenuItem>
                    <MenuItem need="voice.write" onClick={() => setOpen({ replace: v })}>重新上传</MenuItem>
                    <MenuItem danger need="voice.write" onClick={() => remove(v)}>删除</MenuItem>
                  </RowMenu>
                </td>
              </tr>
            )}
          </ListTable>
        )}
      </Load>
      {(open.create || open.replace) && <UploadDialog current={open.replace} taken={(query.data ?? []).map((v) => v.name.toLowerCase())} onClose={close} />}
      {open.view && <VoiceDialog name={open.view} onClose={close} />}
    </>
  )
}

function VoiceDialog({ name, onClose }: { name: string; onClose: () => void }) {
  const query = useQuery(`voice/${name}`, () => api('get', '/voices/{name}', { path: { name } }), 0)
  const allowed = useCan('voice.write')
  return (
    <Modal title={`音色 ${name}`} onClose={onClose}>
      <Load query={query}>
        {(v) => (
          <>
            <dl className="facts mt">
              <div><dt>授权说明</dt><dd>{v.consent}</dd></div>
              {allowed && <div><dt>音频里的文字</dt><dd>{v.text || '没有填'}</dd></div>}
              <div><dt>格式</dt><dd>{v.contentType} · {bytes(v.sizeBytes)}</dd></div>
            </dl>
            <h3 className="subhead">谁用过</h3>
            {v.usage?.length ? v.usage.map((u) => <div className="item" key={u.keyId}><b>{u.keyId === 'internal' ? '体验页' : (u.keyName || `已删除的密钥 ${u.keyId}`)}</b><span className="small muted">{num(u.requests)} 次，最近 <Ago at={u.lastUsedAt} /></span></div>) : <Empty>还没有人用过</Empty>}
          </>
        )}
      </Load>
      <ModalFoot>
        <Btn need="voice.write" title="会记入审计日志" onClick={() => act(async () => {
          const res = await send(buildUrl('/voices/{name}/audio', { name }))
          saveBlob(await res.blob(), name)
        })}>下载参考音频</Btn>
        <Btn onClick={onClose}>关闭</Btn>
      </ModalFoot>
    </Modal>
  )
}

function UploadDialog({ current, taken, onClose }: { current?: Voice; taken: readonly string[]; onClose: () => void }) {
  const services = useServices().data ?? []
  const fallback = useDefaultProject()
  const [f, setF] = useState({ name: current?.name ?? '', consent: current?.consent ?? '', text: current?.text ?? '', description: current?.description ?? '' })
  const [picked, setPicked] = useState(current?.project)
  const project = picked ?? fallback
  const [chosen, setChosen] = useState<string[]>(current?.services ?? [])
  const [audio, setAudio] = useState<File>()
  const own = services.filter((s) => s.kind === 'tts' && (!s.project || s.project === project)).map((s) => s.name)
  const names = [...new Set([...own, ...chosen])]
  // 同名会替换已有的音色，新建时要拦住
  const exists = !current && taken.includes(f.name.trim().toLowerCase())
  const big = (audio?.size ?? 0) > MAX_BYTES
  const save = async () => {
    const form = new FormData()
    for (const [key, value] of Object.entries({ ...f, project, services: chosen.join(',') })) if (value.trim()) form.append(key, value.trim())
    if (audio) form.append('audio', audio)
    if (await act(() => upload<Voice>('/voices', form), current ? '已重新上传' : `已上传音色 ${f.name.trim()}`)) onClose()
  }
  const input = (label: string, key: keyof typeof f, placeholder: string, hint?: string) => (
    <Field label={label} hint={hint}><Input value={f[key]} placeholder={placeholder} disabled={key === 'name' && Boolean(current)} onChange={(e) => setF({ ...f, [key]: e.target.value })} /></Field>
  )
  return (
    <Modal title={current ? `重新上传 ${current.name}` : '上传音色'} onClose={onClose}>
      {input('名字', 'name', 'xiaoming')}
      {exists && <Note status={WARN}>已经有这个名字了。要换音频请用“重新上传”。</Note>}
      {input('授权说明', 'consent', '王小明，2026-12-01 签署授权书，可用于客服语音', '必填：谁在什么时候同意使用这段声音。')}
      <Field label="参考音频" hint="几秒到几十秒清晰的单人语音，最大 10 MB。支持 wav、mp3、flac、ogg、aac、webm、mp4。"><Input type="file" accept="audio/*" onChange={(e) => setAudio(e.target.files?.[0])} /></Field>
      {big && <Note status={WARN}>文件有 {bytes(audio?.size)}，超过 10 MB。</Note>}
      {input('音频里说的内容（可选）', 'text', '', '填了效果更好。')}
      {input('说明（可选）', 'description', '')}
      <ProjectField value={project} onChange={(next) => { setPicked(next); setChosen([]) }} fixed={Boolean(current)} />
      {names.length > 0 && (
        <FieldGroup label="只能用于这些服务（不选为本项目的全部服务）">
          {names.map((n) => <Check key={n} checked={chosen.includes(n)} onChange={(on) => setChosen(on ? [...chosen, n] : chosen.filter((x) => x !== n))}>{n}</Check>)}
        </FieldGroup>
      )}
      <ModalFoot><Btn kind="ghost" onClick={onClose}>取消</Btn><Btn kind="primary" need="voice.write" disabled={!f.name.trim() || !f.consent.trim() || !audio || big || exists} onClick={save}>上传</Btn></ModalFoot>
    </Modal>
  )
}
