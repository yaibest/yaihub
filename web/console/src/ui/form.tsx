// SPDX-License-Identifier: Apache-2.0
// 表单控件。用法和原生控件一致，放在 Field 里会自动和标签关联。
import { cn } from 'cn'
import { SearchIcon } from 'lucide-react'
import { Children, createContext, Fragment, isValidElement, use, useId, type ComponentProps, type ReactElement, type ReactNode } from 'react'
import { Checkbox } from '@/components/ui/checkbox'
import { Input as BaseInput } from '@/components/ui/input'
import { InputGroup, InputGroupAddon, InputGroupInput } from '@/components/ui/input-group'
import { RadioGroup, RadioGroupItem } from '@/components/ui/radio-group'
import { Select as BaseSelect, SelectContent, SelectGroup, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select'
import { Textarea as BaseTextarea } from '@/components/ui/textarea'
import { setQuery, useRoute } from '../lib/router.ts'

const FieldContext = createContext<{ id: string; hint?: string } | undefined>(undefined)
const useField = (id: string | undefined) => {
  const field = use(FieldContext)
  return { id: id ?? field?.id, 'aria-describedby': field?.hint }
}

/** 标签 + 一个控件 + 说明。 */
export function Field({ label, hint, className, children }: { label: string; hint?: ReactNode; className?: string; children: ReactNode }) {
  const id = useId()
  return (
    <div className={cn('field', className)}>
      <label className="name" htmlFor={id}>{label}</label>
      <FieldContext value={{ id, hint: hint ? `${id}-hint` : undefined }}>{children}</FieldContext>
      {hint && <p className="hint" id={`${id}-hint`}>{hint}</p>}
    </div>
  )
}

/** 一组选项（复选框、单选框）和它们的标题。 */
export const FieldGroup = ({ label, disabled, children }: { label: string; disabled?: boolean; children: ReactNode }) => (
  <fieldset className="field" disabled={disabled}><legend className="name">{label}</legend>{children}</fieldset>
)

export function Input({ id, className, ...rest }: ComponentProps<'input'>) {
  const field = useField(id)
  return <BaseInput {...field} {...rest} className={cn(rest.type === 'file' && 'h-auto py-1.5', className)} />
}

export function Textarea({ id, className, ...rest }: ComponentProps<'textarea'>) {
  const field = useField(id)
  return <BaseTextarea {...field} {...rest} className={cn('font-mono text-[13px]', className)} />
}

type OptionProps = { value?: string | number; children?: ReactNode }
/** 展开 <option> 子元素。文字就是值时可以不写 value，和原生的一样。 */
function readOptions(children: ReactNode): { value: string; label: ReactNode }[] {
  return Children.toArray(children).flatMap((child) => {
    if (!isValidElement(child)) return []
    const { value, children: label } = (child as ReactElement<OptionProps>).props
    if (child.type === Fragment) return readOptions(label)
    return [{ value: String(value ?? Children.toArray(label).join('')), label }]
  })
}

/** 下拉框。选项仍写成 <option>，onChange 也和原生的一样从 e.target.value 取值。 */
export function Select({ value, onChange, disabled, children, className, id, size, ...rest }: {
  value: string | number
  onChange: (event: { target: { value: string } }) => void
  disabled?: boolean
  children: ReactNode
  className?: string
  id?: string
  size?: 'sm' | 'default'
  'aria-label'?: string
}) {
  const field = useField(id)
  const options = readOptions(children)
  return (
    <BaseSelect items={options} value={String(value)} disabled={disabled} onValueChange={(next) => next !== null && onChange({ target: { value: next } })}>
      <SelectTrigger {...field} aria-label={rest['aria-label']} size={size} className={cn('w-full', className)}><SelectValue /></SelectTrigger>
      <SelectContent alignItemWithTrigger={false} className="max-w-[min(36rem,90vw)]">
        <SelectGroup>{options.map((o) => <SelectItem key={o.value} value={o.value}>{o.label}</SelectItem>)}</SelectGroup>
      </SelectContent>
    </BaseSelect>
  )
}

export function Check({ checked, onChange, disabled, children }: {
  checked: boolean
  onChange: (checked: boolean) => void
  disabled?: boolean
  children: ReactNode
}) {
  const id = useId()
  return (
    <label className="check">
      <Checkbox checked={checked} disabled={disabled} onCheckedChange={onChange} aria-labelledby={id} />
      <span id={id}>{children}</span>
    </label>
  )
}

/** 每项带一句说明的单选，用卡片列出。 */
export function Choices<T extends string>({ label, value, options, onChange, disabled }: {
  label: string
  value: T
  options: readonly { value: T; title: string; text?: ReactNode }[]
  onChange: (value: T) => void
  disabled?: boolean
}) {
  const id = useId()
  return (
    <RadioGroup aria-label={label} value={value} disabled={disabled} onValueChange={(next) => onChange(next as T)} className="gap-2.5">
      {options.map((o) => (
        <label key={o.value} className={cn('option flex items-start gap-3', disabled && 'cursor-not-allowed opacity-60')}>
          <span className="min-w-0 flex-1"><b id={`${id}-${o.value}`}>{o.title}</b>{o.text && <span>{o.text}</span>}</span>
          <RadioGroupItem value={o.value} aria-labelledby={`${id}-${o.value}`} className="mt-0.5" />
        </label>
      ))}
    </RadioGroup>
  )
}

/** 列表页上方的筛选条，和表格一起固定。 */
export const Toolbar = ({ children }: { children: ReactNode }) => <div className="flex shrink-0 flex-wrap items-center gap-3">{children}</div>

/** 列表的搜索框。搜索词写在地址里；一变就回到第 1 页。 */
export function Search({ label }: { label: string }) {
  const text = useRoute().query.get('q') ?? ''
  return (
    <InputGroup className="w-full sm:w-72">
      <InputGroupInput aria-label={label} placeholder={label} value={text} onChange={(e) => setQuery({ q: e.target.value, page: undefined })} />
      <InputGroupAddon><SearchIcon /></InputGroupAddon>
    </InputGroup>
  )
}
/** 按搜索词筛选：各字段里有一个包含就算符合。 */
export function useSearch(): (...fields: (string | undefined)[]) => boolean {
  const text = (useRoute().query.get('q') ?? '').trim().toLowerCase()
  return (...fields) => fields.some((f) => f?.toLowerCase().includes(text)) || text === ''
}
