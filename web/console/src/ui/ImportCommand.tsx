// SPDX-License-Identifier: Apache-2.0
// 粘贴平时用的启动命令：按现有的卡推荐配置，或原样填进自定义表单。只解析，不执行。
import { useState } from 'react'
import { api } from '../api/client.ts'
import { saveDraft } from '../lib/draft.ts'
import { commandHref, customHref } from '../lib/hub.ts'
import { go } from '../lib/router.ts'
import { Btn, Note } from './basic.tsx'
import { errorText, Modal, ModalFoot } from './dialog.tsx'
import { Field, Textarea } from './form.tsx'
import { useDefaultProject } from './project.tsx'
import { WARN } from './status.tsx'

export function ImportCommand({ source, onClose }: { source: 'huggingface' | 'modelscope'; onClose: () => void }) {
  const project = useDefaultProject()
  const [command, setCommand] = useState('')
  const [error, setError] = useState<string>()
  const [busy, setBusy] = useState(false)
  const parse = async (exact: boolean) => {
    setBusy(true)
    setError(undefined)
    try {
      const { input, service, notes } = await api('post', '/deployments/import-command', { body: { command, project: project || undefined } })
      go(exact ? customHref(input.spec.model, { draft: saveDraft({ input, service, notes }) }) : commandHref(command, source))
      onClose()
    } catch (e) {
      setError(errorText(e))
      setBusy(false)
    }
  }
  return (
    <Modal title="从命令导入" size="lg" onClose={onClose}>
      <Field label="启动命令" hint="支持 vllm serve、python -m sglang.launch_server，以及用它们镜像的 docker run；整段脚本也行。只解析，不会执行。">
        <Textarea className="min-h-56" value={command} spellCheck={false} onChange={(e) => setCommand(e.target.value)} placeholder={'docker run --gpus all -v /data/models:/models \\\n  vllm/vllm-openai:v0.35.0 --model /models/qwen3 --max-model-len 32768'} />
      </Field>
      <p className="hint">命令里的卡数、上下文长度通常是给别的卡写的，“看推荐配置”会按现有的卡重新算。密钥不会带过来，请先存成凭据。</p>
      {error && <Note status={WARN}>{error}</Note>}
      <ModalFoot>
        <Btn onClick={onClose}>取消</Btn>
        <Btn disabled={!command.trim() || busy} onClick={() => parse(true)}>原样填进表单</Btn>
        <Btn kind="primary" disabled={!command.trim() || busy} onClick={() => parse(false)}>看推荐配置</Btn>
      </ModalFoot>
    </Modal>
  )
}
