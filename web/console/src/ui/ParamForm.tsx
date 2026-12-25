// SPDX-License-Identifier: Apache-2.0
// 启动参数的表单和预设。和原始参数文本框是同一份内容的两种显示。
import { useId, useState } from 'react'
import type { EngineParam, EngineVersion, Preset } from '../api/types.ts'
import { applyPreset, changedFrom, fromBudget, rangeHint, readParam, writeParam } from '../lib/params.ts'
import { Note } from './basic.tsx'
import { Check, Field, Input, Select } from './form.tsx'

type Spec = EngineVersion['spec']
/** 一开始就显示的字段数，其余收在“更多参数”里。 */
const FIRST = 4

export function ParamForm({ spec, args, shared, onChange }: { spec: Spec; args: readonly string[]; shared: boolean; onChange: (args: string[]) => void }) {
  const fields = (spec.params ?? []).filter((p) => !(shared && fromBudget(spec, p)))
  const rest = fields.slice(FIRST)
  // 已经用到的默认展开，避免漏看
  const [open] = useState(() => rest.some((p) => readParam(spec, args, p)))
  if (fields.length === 0) return null
  const show = (items: readonly EngineParam[]) => (
    <div className="grid2">
      {items.map((p) => <ParamField key={p.key} param={p} value={readParam(spec, args, p)} onChange={(value) => onChange(writeParam(spec, args, p, value))} />)}
    </div>
  )
  return (
    <>
      {show(fields.slice(0, FIRST))}
      {rest.length > 0 && <details className="mt" open={open}><summary>更多参数（{rest.length}）</summary>{show(rest)}</details>}
    </>
  )
}

function ParamField({ param: p, value, onChange }: { param: EngineParam; value: string; onChange: (value: string) => void }) {
  const list = useId()
  const range = rangeHint(p, value)
  const hint = <>{p.help} <code>{p.flag}</code>{range && <Note>{range}。仍会原样传给引擎。</Note>}</>
  if (p.type === 'bool') {
    // 含义相反的参数，引擎默认是打开的
    const on = value ? value === 'true' : Boolean(p.inverted)
    return (
      <div className="field">
        <Check checked={on} onChange={(next) => onChange(String(next))}>{p.title}</Check>
        <p className="hint">{hint}</p>
      </div>
    )
  }
  if (p.type === 'enum') {
    return (
      <Field label={p.title} hint={hint}>
        <Select value={value} onChange={(e) => onChange(e.target.value)}>
          <option value="">引擎默认</option>
          {p.options?.map((o) => <option key={o.key} value={o.key}>{o.title}</option>)}
          {value && !p.options?.some((o) => o.key === value) && <option value={value}>{value}</option>}
        </Select>
      </Field>
    )
  }
  return (
    <Field label={p.title} hint={hint}>
      <Input value={value} inputMode={p.type === 'text' || p.type === 'tokens' ? undefined : 'decimal'} placeholder="引擎默认" list={p.suggest ? list : undefined} onChange={(e) => onChange(e.target.value)} />
      {p.suggest && <datalist id={list}>{p.suggest.map((x) => <option key={x} value={x} />)}</datalist>}
    </Field>
  )
}

/** 预设：点一下填进表单，标出改过的字段，可以还原。 */
export function PresetPicker({ presets, spec, args, current, onPick }: {
  presets: readonly Preset[]
  spec: Spec
  args: readonly string[]
  current?: string
  onPick: (name: string, args: string[], skipped: string[]) => void
}) {
  if (!spec.params?.length || presets.length === 0) return null
  const chosen = presets.find((p) => p.name === current)
  const pick = (p: Preset) => {
    const next = applyPreset(spec, args, p, chosen)
    onPick(p.name, next.args, next.skipped)
  }
  const changed = chosen ? changedFrom(spec, args, chosen) : []
  return (
    <>
      <PresetOptions presets={presets} value={current} onChange={(name) => { const p = presets.find((x) => x.name === name); if (p) pick(p) }} />
      {chosen && changed.length > 0 && (
        <Note>和“{chosen.title}”不同的：{changed.map((p) => p.title).join('、')}。<button type="button" className="link" onClick={() => pick(chosen)}>还原</button></Note>
      )}
    </>
  )
}

export function PresetOptions({ presets, value, onChange }: { presets: readonly Preset[]; value?: string; onChange: (name: string) => void }) {
  return (
    <div className="options" role="group" aria-label="预设">
      {presets.map((p) => (
        <button key={p.name} type="button" className="option" aria-pressed={p.name === value} onClick={() => onChange(p.name)}>
          <b>{p.title}</b><span>{p.description}</span>
        </button>
      ))}
    </div>
  )
}
