// SPDX-License-Identifier: Apache-2.0
// 设置：用 OIDC 或 LDAP 登录，用户组到角色和项目的映射。
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { useProjects, useSecrets } from '../api/hooks.ts'
import type { GroupRule, Identity, Role } from '../api/types.ts'
import { ROLE_LABEL, useCan } from '../lib/permissions.ts'
import { compact } from '../lib/text.ts'
import { Btn, Code, Empty, Note } from '../ui/basic.tsx'
import { Check, Field, FieldGroup, Input, Select } from '../ui/form.tsx'
import { SecretSelect } from '../ui/EnvSettingsForm.tsx'
import { WARN } from '../ui/status.tsx'
import { FormPage, FormSection } from '../ui/form-page.tsx'
import { saveSettings, TestButton, type TabProps } from './settingsTab.tsx'

const ROLES: Role[] = ['user', 'viewer', 'operator', 'admin']

export function IdentityTab({ current, reload }: TabProps) {
  const [base] = useState(current)
  const allowed = useCan('settings.write')
  const secrets = useSecrets().data ?? []
  const projects = useProjects().data ?? []
  const [oidc, setOidc] = useState(() => ({ issuer: '', clientId: '', ...base.identity?.oidc }))
  const [scopes, setScopes] = useState(() => base.identity?.oidc?.scopes?.join(' ') ?? '')
  const [ldap, setLdap] = useState(() => ({ url: '', baseDn: '', ...base.identity?.ldap }))
  const [rules, setRules] = useState<GroupRule[]>(base.identity?.groupRules ?? [])
  const [defaultRole, setDefaultRole] = useState(base.identity?.defaultRole ?? '')
  const [defaultProjects, setDefaultProjects] = useState<string[]>(base.identity?.defaultProjects ?? [])
  const [who, setWho] = useState('')
  const next: Identity = compact<Identity>({
    oidc: oidc.issuer.trim() || oidc.clientId.trim() ? { ...oidc, scopes: scopes.split(/\s+/).filter(Boolean) } : undefined,
    ldap: ldap.url.trim() || ldap.baseDn.trim() ? ldap : undefined,
    groupRules: rules,
    defaultRole,
    defaultProjects: defaultRole ? defaultProjects : [],
  })
  // 和打开时的内容比较，不受字段顺序影响
  const [opened] = useState(() => JSON.stringify(next))
  const dirty = JSON.stringify(next) !== opened
  const oidcText = (label: string, key: 'issuer' | 'clientId' | 'title' | 'usernameClaim' | 'groupsClaim', placeholder = '') => (
    <Field label={label}><Input disabled={!allowed} placeholder={placeholder} value={oidc[key] ?? ''} onChange={(e) => setOidc({ ...oidc, [key]: e.target.value })} /></Field>
  )
  const ldapText = (label: string, key: 'url' | 'bindDn' | 'baseDn' | 'userFilter' | 'usernameAttribute' | 'groupAttribute' | 'groupBaseDn' | 'groupFilter', placeholder = '') => (
    <Field label={label}><Input disabled={!allowed} placeholder={placeholder} value={ldap[key] ?? ''} onChange={(e) => setLdap({ ...ldap, [key]: e.target.value })} /></Field>
  )
  const setRule = (at: number, patch: Partial<GroupRule>) => setRules(rules.map((r, i) => (i === at ? { ...r, ...patch } : r)))
  const enabled = Boolean(oidc.enabled || ldap.enabled)
  const bad = oidc.enabled && !(oidc.issuer.trim() && oidc.clientId.trim())
    ? '启用单点登录要填发行方地址和客户端编号。'
    : ldap.enabled && !(ldap.url.trim() && ldap.baseDn.trim())
      ? '启用 LDAP 要填地址和搜索起点。'
      : rules.some((r) => !r.group.trim())
        ? '用户组不能为空。'
        : undefined
  return (
    <FormPage dirty={dirty} problem={bad} need="settings.write" onSave={() => saveSettings(base, { identity: next }, reload)} onReset={reload}>
      <FormSection title="单点登录（OIDC）" note="跳转到公司的登录页，登录后回来。用授权码加 PKCE。">
        <Check disabled={!allowed} checked={oidc.enabled ?? false} onChange={(on) => setOidc({ ...oidc, enabled: on })}>启用</Check>
        <div className="grid2">
          {oidcText('发行方地址（issuer）', 'issuer', 'https://sso.corp/realms/main')}
          {oidcText('登录按钮上的文字', 'title', '用公司账号登录')}
          {oidcText('客户端编号（client_id）', 'clientId', 'yaihub')}
          <SecretSelect label="客户端密钥的凭据" empty="公共客户端，不需要" disabled={!allowed} value={oidc.clientSecret ?? ''} type={['token', 'opaque']} secrets={secrets} onChange={(clientSecret) => setOidc({ ...oidc, clientSecret })} />
          <Field label="权限范围（空格分隔）"><Input disabled={!allowed} placeholder="openid profile email" value={scopes} onChange={(e) => setScopes(e.target.value)} /></Field>
          {oidcText('用户名取自哪个字段', 'usernameClaim', 'preferred_username')}
          {oidcText('用户组取自哪个字段', 'groupsClaim', 'groups')}
        </div>
        <p className="hint">在单点登录系统里，把下面的地址登记为回调地址。控制面设置了别的对外地址时，把前半部分换成那个地址。</p>
        <Code text={`${location.origin}/api/v1/auth/oidc/callback`} />
        <div className="mt"><TestButton target="oidc" dirty={dirty || !base.identity?.oidc} label="检查能否连上" /></div>
      </FormSection>
      <FormSection title="LDAP" note="在登录页直接输入企业账号的用户名和密码。">
        <Check disabled={!allowed} checked={ldap.enabled ?? false} onChange={(on) => setLdap({ ...ldap, enabled: on })}>启用</Check>
        <div className="grid2">
          {ldapText('地址', 'url', 'ldaps://ldap.corp:636')}
          {ldapText('从哪里开始找用户', 'baseDn', 'ou=people,dc=corp,dc=com')}
          {ldapText('查找用的账号（DN）', 'bindDn', 'cn=reader,dc=corp,dc=com')}
          <SecretSelect label="查找账号的密码（凭据）" disabled={!allowed} value={ldap.bindSecret ?? ''} type={['token', 'opaque']} secrets={secrets} onChange={(bindSecret) => setLdap({ ...ldap, bindSecret })} />
          {ldapText('用户过滤条件', 'userFilter', '(&(objectClass=person)(uid={username}))')}
          {ldapText('用户名属性', 'usernameAttribute', 'uid')}
          {ldapText('用户条目上的用户组属性', 'groupAttribute', 'memberOf')}
          {ldapText('在哪里查用户组（可选）', 'groupBaseDn', '没有 memberOf 时填')}
          {ldapText('用户组过滤条件', 'groupFilter', '(member={dn})')}
        </div>
        <p className="hint">ldap:// 开头的地址会先升级到 TLS，对方不支持时不登录。内部 CA 用全局环境配置里的那一份。</p>
        <div className="mt flex flex-wrap items-end gap-3">
          <Field label="试着查找的用户名" className="mt-0! w-60"><Input value={who} disabled={!allowed} onChange={(e) => setWho(e.target.value)} /></Field>
          <TestButton target="ldap" name={who} dirty={dirty || !base.identity?.ldap} label="检查" />
        </div>
      </FormSection>
      <FormSection title="用户组映射" note="每次登录时按这里更新角色和项目。匹配多个用户组时，取权限最高的角色，项目取并集。" actions={<Btn small icon={Plus} need="settings.write" onClick={() => setRules([...rules, { group: '', role: 'viewer', projects: [] }])}>添加</Btn>}>
        {rules.length === 0 && <Empty>还没有映射</Empty>}
        {rules.map((r, i) => (
          <div className="inset" key={i}>
            <div className="grid2">
              <Field label="用户组"><Input disabled={!allowed} value={r.group} placeholder="ai-ops，LDAP 也可以写完整 DN" onChange={(e) => setRule(i, { group: e.target.value })} /></Field>
              <Field label="角色"><Select disabled={!allowed} value={r.role} onChange={(e) => setRule(i, { role: e.target.value as Role })}>{ROLES.map((x) => <option key={x} value={x}>{ROLE_LABEL[x]}</option>)}</Select></Field>
            </div>
            {r.role !== 'admin' && <div className="row">{projects.map((p) => <Check key={p.name} disabled={!allowed} checked={r.projects?.includes(p.name) ?? false} onChange={(on) => setRule(i, { projects: on ? [...(r.projects ?? []), p.name] : r.projects?.filter((x) => x !== p.name) })}>{p.name}</Check>)}</div>}
            <div className="row end"><Btn small kind="ghost danger" need="settings.write" onClick={() => setRules(rules.filter((_, at) => at !== i))}>移除</Btn></div>
          </div>
        ))}
        <Field label="没有匹配任何用户组时">
          <Select disabled={!allowed} value={defaultRole} onChange={(e) => setDefaultRole(e.target.value as typeof defaultRole)}>
            <option value="">不允许登录</option><option value="user">允许，角色是使用者</option><option value="viewer">允许，角色是只读</option><option value="operator">允许，角色是运维</option>
          </Select>
        </Field>
        {defaultRole !== '' && (
          <FieldGroup label="这些人加入哪些项目">
            <div className="row">{projects.map((p) => <Check key={p.name} disabled={!allowed} checked={defaultProjects.includes(p.name)} onChange={(on) => setDefaultProjects(on ? [...defaultProjects, p.name] : defaultProjects.filter((x) => x !== p.name))}>{p.name}</Check>)}</div>
            {defaultProjects.length === 0 && <p className="hint">一个都不选时，他们登录后看不到任何服务，要等人把他们加进项目。</p>}
          </FieldGroup>
        )}
        <p className="hint">在用户组里移除一个人后，已登录的会话最多还能用 24 小时；要立刻生效，请在“用户与角色”里停用。</p>
        {enabled && rules.length === 0 && defaultRole === '' && <Note status={WARN}>没有映射，也不允许默认登录，所以企业账号都登录不了。</Note>}
        <Note>本地管理员账号始终可以登录，单点登录或 LDAP 出问题时用它进来修。</Note>
      </FormSection>
    </FormPage>
  )
}
