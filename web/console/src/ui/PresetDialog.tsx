// SPDX-License-Identifier: Apache-2.0
// 把表单里现在的配置存为预设。
import { useState } from 'react'
import { api } from '../api/client.ts'
import type { EngineVersion, Preset } from '../api/types.ts'
import { NAME_RULE } from '../lib/deploymentForm.ts'
import { toPreset } from '../lib/params.ts'
import { Btn, Note } from './basic.tsx'
import { act, Modal, ModalFoot } from './dialog.tsx'
import { Field, Input } from './form.tsx'

export function SavePreset({ spec, args, project, presets, current, onSaved, onClose }: {
  spec: EngineVersion['spec']
  args: readonly string[]
  project: string
  /** 全部能看到的预设，用来判断名字有没有被占用。 */
  presets: readonly Preset[]
  /** 正在用的预设：是自己存的就默认覆盖它。 */
  current?: Preset
  onSaved: (name: string) => void
  onClose: () => void
}) {
  const own = current?.project ? current : undefined
  const [title, setTitle] = useState(own?.title ?? '')
  const [name, setName] = useState(own?.name ?? '')
  const [description, setDescription] = useState(own?.description ?? '')
  const [concurrency, setConcurrency] = useState(String(current?.concurrency ?? 4))
  const { values, left } = toPreset(spec, args)
  const same = presets.find((p) => p.name === name.trim())
  const goal = Number(concurrency)
  const problem = Object.keys(values).length === 0 ? '表单里还没有能存的配置。'
    : !NAME_RULE.test(name.trim()) ? (name.trim() ? '名字只能用小写字母、数字、点和短横线，且以字母或数字开头和结尾。' : undefined)
    : same && !same.project ? `“${same.name}”是内置预设，请换一个名字。`
    : same && same.project !== project ? `名字 ${same.name} 已被占用，请换一个。`
    : !(goal > 0) ? '目标并发要大于 0。' : undefined
  const save = async () => {
    const body = { name: name.trim(), project, version: same?.version, spec: { title: title.trim() || undefined, description: description.trim() || undefined, values, concurrency: goal } }
    const ok = await act(
      () => (same ? api('put', '/presets/{name}', { path: { name: same.name }, body }) : api('post', '/presets', { body })),
      same ? '已更新预设' : '已存为预设',
    )
    if (!ok) return
    onSaved(body.name)
    onClose()
  }
  return (
    <Modal title="存为预设" onClose={onClose}>
      <div className="grid2">
        <Field label="标题"><Input value={title} placeholder="客服对话" onChange={(e) => setTitle(e.target.value)} /></Field>
        <Field label="名字" hint="命令行和 YAML 里用，项目成员都能用这个预设。"><Input value={name} placeholder="support" onChange={(e) => setName(e.target.value)} /></Field>
      </div>
      <Field label="说明"><Input value={description} placeholder="适合什么场景" onChange={(e) => setDescription(e.target.value)} /></Field>
      <Field label="目标并发" hint="算推荐配置时，尽量同时放得下这么多个用满上下文的请求。"><Input inputMode="decimal" value={concurrency} onChange={(e) => setConcurrency(e.target.value)} /></Field>
      <h3 className="subhead">会存下来的</h3>
      <ul className="small">{(spec.params ?? []).filter((p) => values[p.key] !== undefined).map((p) => <li key={p.key}>{p.title}：{p.options?.find((o) => o.key === values[p.key])?.title ?? values[p.key]}</li>)}</ul>
      {left.length > 0 && <Note>不会存的：{left.join('、')}。这些只适合当前的引擎或模型，换一个就不一定对。</Note>}
      {problem && <p className="hint">{problem}</p>}
      {same?.project === project && !problem && <Note>会覆盖已有的预设“{same.title}”，不影响用它建好的部署。</Note>}
      <ModalFoot>
        <Btn onClick={onClose}>取消</Btn>
        <Btn kind="primary" disabled={!name.trim() || Boolean(problem)} onClick={save}>{same ? '覆盖' : '保存'}</Btn>
      </ModalFoot>
    </Modal>
  )
}
