import * as React from "react"
import { toast } from "sonner"
import { PageBody, SimpleSelect, type Option } from "@/components/common"
import { Button } from "@/components/ui/button"
import { Card, CardContent } from "@/components/ui/card"
import { Checkbox } from "@/components/ui/checkbox"
import { Field, FieldContent, FieldDescription, FieldGroup, FieldLabel, FieldLegend, FieldSet } from "@/components/ui/field"
import { Input } from "@/components/ui/input"
import { InputGroup, InputGroupAddon, InputGroupInput, InputGroupText } from "@/components/ui/input-group"
import { Switch } from "@/components/ui/switch"
import { Textarea } from "@/components/ui/textarea"
import { useDirty } from "@/lib/router"

type Values = Record<string, string | boolean | string[]>
type Base = { key: string; label: string; hint?: string; when?: string }
export type FieldSpec = Base & (
  | { kind?: "text"; placeholder?: string }
  | { kind: "number"; unit: string; placeholder?: string }
  | { kind: "lines"; placeholder?: string }
  | { kind: "select"; options: Option[] }
  | { kind: "switch" }
  | { kind: "checks"; options: string[] }
)
export type Section = { title: string; description?: string; fields: FieldSpec[]; footer?: (values: Values, dirty: boolean) => React.ReactNode }

/** 只有表单在滚动，保存条停在底部；宽屏右侧可以跳到某一段。 */
export function SettingsForm({ sections, initial, validate, children }: {
  sections: Section[]
  initial: Values
  validate?: (values: Values) => string | undefined
  /** 跟在表单后面一起滚动的内容 */
  children?: React.ReactNode
}) {
  const [saved, setSaved] = React.useState(initial)
  const [values, setValues] = React.useState(initial)
  const dirty = JSON.stringify(values) !== JSON.stringify(saved)
  const problem = validate?.(values)
  useDirty(dirty)
  return (
    <form className="roomy:flex roomy:min-h-0 roomy:flex-1 roomy:flex-col" onSubmit={(e) => {
      e.preventDefault()
      if (problem) return
      setSaved(values)
      toast.success("设置已保存")
    }}>
      <PageBody className="xl:grid xl:grid-cols-[minmax(0,1fr)_11rem] xl:gap-12">
        <div className="flex flex-col gap-4">
          {sections.map((s) => (
            <Card key={s.title} data-section={s.title} className="scroll-mt-2">
              <CardContent className="grid gap-6 lg:grid-cols-[15rem_minmax(0,44rem)] lg:gap-14 lg:py-2">
                <div className="flex flex-col gap-2">
                  <h2 className="font-heading text-base font-semibold tracking-tight">{s.title}</h2>
                  {s.description && <p className="text-sm leading-relaxed text-muted-foreground">{s.description}</p>}
                </div>
                <div className="flex flex-col gap-6">
                  <FieldGroup className="grid items-start gap-x-6 sm:grid-cols-2">
                    {s.fields.filter((f) => !f.when || values[f.when]).map((f) => (
                      <div key={f.key} className={f.kind === "number" ? undefined : "sm:col-span-2"}>
                        <SpecField spec={f} value={values[f.key]} onChange={(v) => setValues((old) => ({ ...old, [f.key]: v }))} />
                      </div>
                    ))}
                  </FieldGroup>
                  {s.footer?.(values, dirty)}
                </div>
              </CardContent>
            </Card>
          ))}
          {children}
        </div>
        <Outline titles={sections.map((s) => s.title)} />
      </PageBody>
      {dirty && (
        <div role="status" className="sticky bottom-0 z-20 shrink-0 roomy:overflow-y-hidden roomy:[scrollbar-gutter:stable] animate-in border-t bg-card fade-in slide-in-from-bottom-4">
          <div className="mx-auto flex w-full max-w-[100rem] flex-wrap items-center gap-3 px-4 py-3 text-sm sm:px-6 lg:px-8">
            <span className={problem ? "text-destructive" : "font-medium"}>{problem ?? "有未保存的修改"}</span>
            <div className="ml-auto flex gap-3">
              <Button type="button" variant="ghost" onClick={() => setValues(saved)}>放弃</Button>
              <Button type="submit" disabled={Boolean(problem)}>保存</Button>
            </div>
          </div>
        </div>
      )}
    </form>
  )
}

function Outline({ titles }: { titles: string[] }) {
  const nav = React.useRef<HTMLElement>(null)
  const [current, setCurrent] = React.useState<string | undefined>(titles[0])
  const find = (title?: string) => [...(nav.current?.closest("form")?.querySelectorAll<HTMLElement>("[data-section]") ?? [])].filter((el) => !title || el.dataset.section === title)
  React.useEffect(() => {
    const box = nav.current?.closest<HTMLElement>("[data-scroll]")
    if (!box) return
    const onScroll = () => {
      const top = box.getBoundingClientRect().top + 96
      const atEnd = box.scrollTop > 0 && box.scrollTop + box.clientHeight >= box.scrollHeight - 2
      const all = find()
      const now = atEnd ? all.at(-1) : (all.filter((el) => el.getBoundingClientRect().top <= top).at(-1) ?? all[0])
      setCurrent(now?.dataset.section)
    }
    box.addEventListener("scroll", onScroll, { passive: true })
    return () => box.removeEventListener("scroll", onScroll)
  }, [])
  return (
    <nav ref={nav} aria-label="本页内容" className="sticky top-0 hidden self-start xl:block">
      <ul className="flex flex-col gap-1 border-l">
        {titles.map((t) => (
          <li key={t}>
            <button type="button" aria-current={t === current || undefined} onClick={() => find(t)[0]?.scrollIntoView({ block: "start", behavior: "smooth" })}
              className="-ml-px w-full border-l border-transparent py-1.5 pl-4 text-left text-sm text-muted-foreground outline-none hover:text-foreground focus-visible:text-foreground aria-[current=true]:border-foreground aria-[current=true]:font-medium aria-[current=true]:text-foreground">{t}</button>
          </li>
        ))}
      </ul>
    </nav>
  )
}

function SpecField({ spec, value, onChange }: { spec: FieldSpec; value: Values[string] | undefined; onChange: (v: Values[string]) => void }) {
  const id = React.useId()
  const hint = spec.hint && <FieldDescription>{spec.hint}</FieldDescription>
  const text = typeof value === "string" ? value : ""
  if (spec.kind === "switch") {
    return (
      <Field orientation="horizontal">
        <FieldContent><FieldLabel htmlFor={id}>{spec.label}</FieldLabel>{hint}</FieldContent>
        <Switch id={id} checked={value === true} onCheckedChange={onChange} />
      </Field>
    )
  }
  if (spec.kind === "checks") {
    const list = Array.isArray(value) ? value : []
    return (
      <FieldSet>
        <FieldLegend variant="label">{spec.label}</FieldLegend>
        <FieldGroup data-slot="checkbox-group">
          {spec.options.map((o) => (
            <Field key={o} orientation="horizontal">
              <Checkbox id={`${id}-${o}`} checked={list.includes(o)} onCheckedChange={(on) => onChange(on ? [...list, o] : list.filter((x) => x !== o))} />
              <FieldLabel htmlFor={`${id}-${o}`}>{o}</FieldLabel>
            </Field>
          ))}
        </FieldGroup>
      </FieldSet>
    )
  }
  return (
    <Field>
      <FieldLabel htmlFor={id}>{spec.label}</FieldLabel>
      {spec.kind === "select" ? (
        <SimpleSelect id={id} value={text} options={spec.options} onChange={onChange} />
      ) : spec.kind === "lines" ? (
        <Textarea id={id} className="font-mono" placeholder={spec.placeholder} value={text} onChange={(e) => onChange(e.target.value)} />
      ) : spec.kind === "number" ? (
        <InputGroup>
          <InputGroupInput id={id} type="number" min={0} placeholder={spec.placeholder} value={text} onChange={(e) => onChange(e.target.value)} />
          <InputGroupAddon align="inline-end"><InputGroupText>{spec.unit}</InputGroupText></InputGroupAddon>
        </InputGroup>
      ) : (
        <Input id={id} placeholder={spec.placeholder} value={text} onChange={(e) => onChange(e.target.value)} />
      )}
      {hint}
    </Field>
  )
}
