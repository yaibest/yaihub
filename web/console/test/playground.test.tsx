// SPDX-License-Identifier: Apache-2.0
// 体验页的三种调用和示例代码，以及 API 密钥的创建、吊销、最近使用（1A-K9）。
import { screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'
import { choose, confirmBox, openApp, panel, rowAction, useMockServer } from './helpers.tsx'

let server: ReturnType<typeof useMockServer>
beforeEach(() => {
  server = useMockServer()
})
const writes = () => server.calls.filter((c) => c.method !== 'GET')
const code = async () => (await panel('同样的请求，用代码调用')).getByText(/YAIHUB_KEY/, { selector: 'pre, pre *' }).textContent

describe('体验', () => {
  it('对话：代码里是刚发的内容，能切换 Python', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/playground?service=qwen4')
    await user.type(await screen.findByLabelText('消息'), "it's ok")
    await user.click(screen.getByRole('button', { name: '发送' }))
    await screen.findByTestId('handled-by')
    await waitFor(async () => expect(await code()).toContain('https://ai.corp:8000/v1/chat/completions'))
    // 单引号要转义，复制出去才能执行
    expect(await code()).toContain(`{"model":"qwen4","messages":[{"role":"user","content":"it'\\''s ok"}],"stream":true}`)
    await user.click(screen.getByRole('button', { name: 'Python' }))
    expect(await code()).toContain(`messages=[{"role": "user", "content": "it's ok"}]`)
  })
  it('看图：选择、粘贴、去掉图片，最多 4 张；请求和代码里都带图片', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('createImageBitmap', async (f: File) => {
      if (f.name.startsWith('bad')) throw new Error('decode')
      return { width: 640, height: 480, close: () => undefined }
    })
    openApp('admin', '#/playground?service=qwen4')
    await screen.findByLabelText('消息')
    expect(await code()).toContain('base64 < photo.jpg') // 模型能看图，还没发消息时例子就带图片
    const png = (name: string) => new File(['png'], name, { type: 'image/png' })
    const files = screen.getByLabelText('图片文件')
    await user.upload(files, [png('a.png'), png('b.png')])
    expect(await screen.findAllByAltText(/^要发送的/)).toHaveLength(2)
    await user.click(screen.getByRole('button', { name: '去掉第 1 张图片' }))
    expect(screen.getAllByAltText(/^要发送的/)).toHaveLength(1)
    await user.click(screen.getByLabelText('消息'))
    await user.paste({ files: [png('c.png')], getData: () => '' } as unknown as DataTransfer)
    await waitFor(() => expect(screen.getAllByAltText(/^要发送的/)).toHaveLength(2))
    await user.upload(files, [png('bad.png')])
    expect((await screen.findByRole('alert')).textContent).toContain('浏览器打不开 bad.png')
    await user.upload(files, [png('d.png'), png('e.png'), png('f.png')])
    await waitFor(() => expect(screen.getAllByAltText(/^要发送的/)).toHaveLength(4))
    expect(screen.getByRole('alert').textContent).toContain('最多 4 张')
    expect((screen.getByRole('button', { name: '添加图片' }) as HTMLButtonElement).disabled).toBe(true)

    await user.type(screen.getByLabelText('消息'), '这是$什么')
    await user.click(screen.getByRole('button', { name: '发送' }))
    await screen.findByTestId('handled-by')
    expect(screen.queryAllByAltText(/^要发送的/)).toHaveLength(0)
    expect(screen.getAllByAltText(/^第 \d 张图片/)).toHaveLength(4)
    const url = `data:image/png;base64,${btoa('png')}`
    const sent = writes().at(-1)?.body as { messages: unknown[] }
    expect(sent.messages).toEqual([{ role: 'user', content: [...Array<unknown>(4).fill({ type: 'image_url', image_url: { url } }), { type: 'text', text: '这是$什么' }] }])
    expect(await code()).toContain('这是\\$什么') // 在 heredoc 里要转义
    await user.click(screen.getByRole('button', { name: 'Python' }))
    expect(await code()).toContain('base64.b64encode(open("photo.jpg", "rb").read())')
  })
  it('看图：模型不能看图时没有添加图片的按钮，不知道时有', async () => {
    openApp('admin', '#/playground?service=deepseek')
    await screen.findByLabelText('消息')
    expect(screen.queryByRole('button', { name: '添加图片' })).toBeNull()
    location.hash = '#/playground?service=glm-5.3-flash'
    expect(await screen.findByRole('button', { name: '添加图片' })).toBeTruthy()
    expect(await code()).not.toContain('photo.jpg')
  })
  it('语音识别：上传文件，显示文字、处理它的副本和代码', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/playground')
    await user.click(await screen.findByRole('button', { name: '语音识别' }))
    await user.upload(screen.getByLabelText('音频文件'), new File(['RIFF0000'], 'meeting.wav', { type: 'audio/wav' }))
    expect(await screen.findByText(/各位同事下午好/)).toBeTruthy()
    expect(screen.getByText('meeting.wav · 8 B')).toBeTruthy()
    expect(screen.getByTestId('handled-by').textContent).toMatch(/处理 [\d,]+ ms · 由 asr → qwen3-asr-1\.7b 的副本 #1 处理/)
    const [call] = writes()
    expect(call?.path).toBe('/playground/v1/audio/transcriptions')
    expect((call?.body as FormData).get('model')).toBe('asr')
    expect(((call?.body as FormData).get('file') as File).name).toBe('meeting.wav')
    expect(await code()).toContain('/v1/audio/transcriptions')
    expect(await code()).toContain('-F model=asr -F file=@meeting.wav')
  })
  it('语音合成：按所选音色和格式合成，可以播放，代码跟着变', async () => {
    const user = userEvent.setup()
    const create = vi.fn((_: Blob) => 'blob:tts')
    const revoke = vi.fn()
    vi.stubGlobal('URL', Object.assign(URL, { createObjectURL: create, revokeObjectURL: revoke }))
    openApp('zhang', '#/playground?service=tts')
    const text = await screen.findByLabelText('要合成的文字')
    await user.clear(text)
    await user.type(text, '你好')
    const voice = screen.getByRole('combobox', { name: /^音色/ })
    await user.clear(voice)
    await user.type(voice, 'xiaoming')
    await choose(user, screen.getByRole('combobox', { name: '格式' }), 'mp3')
    await user.click(screen.getByRole('button', { name: '合成' }))
    expect((await screen.findByTestId('handled-by')).textContent).toContain('由 tts → qwen3-tts-1.7b 的副本 #1 处理')
    expect(document.querySelector('audio')?.getAttribute('src')).toBe('blob:tts')
    expect(create.mock.calls[0]?.[0].size).toBeGreaterThan(1000)
    expect(writes().map((c) => [c.path, c.body])).toEqual([['/playground/v1/audio/speech', { model: 'tts', input: '你好', voice: 'xiaoming', response_format: 'mp3' }]])
    expect(await code()).toContain('{"model":"tts","input":"你好","voice":"xiaoming","response_format":"mp3"}')
    expect(await code()).toContain('-o hello.mp3')
    location.hash = '#/keys'
    await waitFor(() => expect(revoke).toHaveBeenCalledWith('blob:tts'))
  })
  it('图片生成：按尺寸、张数、步数出图，可以下载；加参考图后走编辑接口', async () => {
    const user = userEvent.setup()
    vi.stubGlobal('createImageBitmap', async () => ({ width: 640, height: 480, close: () => undefined }))
    openApp('zhang', '#/playground?service=image')
    const prompt = await screen.findByLabelText('提示词')
    expect(await code()).toContain('/v1/images/generations')
    await user.clear(prompt)
    await user.type(prompt, "it's a fox")
    await choose(user, screen.getByRole('combobox', { name: '尺寸' }), '512 × 512')
    await choose(user, screen.getByRole('combobox', { name: '张数' }), '2')
    await user.type(screen.getByLabelText(/^步数/), '8')
    await user.click(screen.getByRole('button', { name: '生成' }))
    expect((await screen.findByTestId('handled-by')).textContent).toMatch(/512 × 512 · 共 [\d.]+ 秒 · 由 image → flux\.2-klein-4b 的副本 #1 处理/)
    expect(screen.getAllByAltText(/^生成的第/)).toHaveLength(2)
    expect(screen.getByRole('link', { name: '下载第 2 张图片' }).getAttribute('download')).toMatch(/^image-2\./)
    expect(writes().at(-1)).toMatchObject({ path: '/playground/v1/images/generations', body: { model: 'image', prompt: "it's a fox", size: '512x512', n: 2, num_inference_steps: 8, response_format: 'b64_json' } })
    expect(await code()).toContain(`{"model":"image","prompt":"it'\\''s a fox","size":"512x512","n":2,"num_inference_steps":8}`)

    await user.upload(screen.getByLabelText('图片文件'), [new File(['png'], 'a.png', { type: 'image/png' }), new File(['jpg'], 'b.jpg', { type: 'image/jpeg' })])
    expect(await screen.findAllByAltText(/^要发送的/)).toHaveLength(2)
    await choose(user, screen.getByRole('combobox', { name: '尺寸' }), '和参考图一样')
    await user.click(screen.getByRole('button', { name: '修改图片' }))
    await waitFor(() => expect(writes().at(-1)?.path).toBe('/playground/v1/images/edits'))
    const form = writes().at(-1)?.body as FormData
    expect(form.get('size')).toBeNull()
    expect(form.get('n')).toBe('2')
    expect((form.getAll('image[]') as File[]).map((f) => [f.type, f.size])).toEqual([['image/png', 3], ['image/jpeg', 3]])
    expect(await code()).toContain("-F image=@photo.jpg -F n=2 -F num_inference_steps=8 \\\n  --form-string 'prompt=it'\\''s a fox'")
    await user.click(screen.getByRole('button', { name: 'Python' }))
    expect(await code()).toContain('client.images.edit(')
  })
  it('没有可用副本时说明原因', async () => {
    const user = userEvent.setup()
    openApp('zhang', '#/playground?service=deepseek')
    await user.type(await screen.findByLabelText('消息'), '在吗')
    await user.click(screen.getByRole('button', { name: '发送' }))
    expect((await screen.findByRole('alert')).textContent).toContain('没有可用的副本')
  })
})

describe('API 密钥', () => {
  const line = (name: string) => within(screen.getByText(name, { selector: 'td' }).closest('tr') as HTMLElement)
  it('显示最近使用和状态', async () => {
    openApp('admin', '#/keys')
    await screen.findByText('客服系统')
    expect(line('客服系统').getByText(/^(刚刚|\d+ 秒前)$/)).toBeTruthy()
    expect(line('客服系统').getByText('18,432')).toBeTruthy()
    expect(line('旧版脚本').getByText(/^[89] 天前$/)).toBeTruthy()
    expect(line('旧版脚本').getByText('已过期')).toBeTruthy()
    expect(line('测试').getByText('从未使用')).toBeTruthy()
    expect(line('测试').getByText('已吊销')).toBeTruthy()
    expect(line('测试').queryByRole('button')).toBeNull()
  })
  it('创建时可以限定服务和有效期，列表里只有前缀', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/keys')
    await user.click(await screen.findByRole('button', { name: '新建密钥' }))
    await user.type(screen.getByLabelText('名称'), '门户')
    await user.type(screen.getByLabelText(/^有效期至/), '2027-06-30')
    await user.click(screen.getByRole('checkbox', { name: '只允许访问指定的服务' }))
    expect(screen.getByRole<HTMLButtonElement>('button', { name: '创建' }).disabled).toBe(true)
    await user.click(await screen.findByRole('checkbox', { name: 'qwen4' }))
    await user.click(screen.getByRole('button', { name: '创建' }))
    await user.click(await screen.findByRole('button', { name: '已保存，关闭' }))
    expect(writes()[0]).toMatchObject({ method: 'POST', path: '/api-keys', body: { name: '门户', owner: 'admin', services: ['qwen4'], expiresAt: new Date('2027-06-30T23:59:59').toISOString() } })
    expect((await screen.findByText('门户')).closest('tr')?.textContent).toContain('yk_5d1c…')
  })
  it('吊销要确认，之后不能再改', async () => {
    const user = userEvent.setup()
    openApp('admin', '#/keys')
    await screen.findByText('客服系统')
    const ask = async () => {
      await rowAction(user, '客服系统', '吊销')
      return confirmBox('吊销密钥 客服系统？')
    }
    let dialog = await ask()
    expect(dialog.getByText(/立刻收到 401.*今天它已经发了 18,432 个请求/)).toBeTruthy()
    await user.click(dialog.getByRole('button', { name: '取消' }))
    expect(writes()).toHaveLength(0)
    dialog = await ask()
    await user.click(dialog.getByRole('button', { name: '吊销' }))
    expect(await line('客服系统').findByText('已吊销')).toBeTruthy()
    expect(line('客服系统').queryByRole('button')).toBeNull()
    expect(writes().map((c) => [c.method, c.path])).toEqual([['DELETE', '/api-keys/k1']])
  })
})

it('设置：允许请求里的图片来自哪些域名', async () => {
  const user = userEvent.setup()
  openApp('admin', '#/settings')
  await user.type(await screen.findByRole('textbox', { name: /来自哪些域名/ }), 'img.example.com\n\ncdn.example.com')
  await user.click(screen.getByRole('button', { name: /保存/ }))
  await waitFor(() => expect(writes().at(-1)).toMatchObject({ method: 'PUT', path: '/settings', body: { mediaDomains: ['img.example.com', 'cdn.example.com'] } }))
})
