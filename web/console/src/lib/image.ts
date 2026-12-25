// SPDX-License-Identifier: Apache-2.0
// 体验页发送图片前的处理：缩小，再转成可以放进请求的 data: 地址。

export const MAX_SIDE = 2048
/** 各引擎都能直接读的格式。 */
const PLAIN = ['image/jpeg', 'image/png', 'image/webp']
const PLAIN_BYTES = 4 << 20

/** 长边超过上限时，等比缩小后的尺寸。 */
export function shrunk(width: number, height: number, side = MAX_SIDE): [number, number] {
  const k = Math.min(1, side / Math.max(width, height))
  return [Math.max(1, Math.round(width * k)), Math.max(1, Math.round(height * k))]
}

const asDataUrl = (file: Blob) => new Promise<string>((resolve, reject) => {
  const reader = new FileReader()
  reader.onload = () => resolve(String(reader.result))
  reader.onerror = () => reject(new Error('读不了这个文件'))
  reader.readAsDataURL(file)
})

export async function readImage(file: File): Promise<string> {
  let bitmap: ImageBitmap
  try {
    bitmap = await createImageBitmap(file)
  } catch {
    throw new Error(`浏览器打不开 ${file.name}，请换成 JPEG、PNG 或 WebP 图片`)
  }
  try {
    const [width, height] = shrunk(bitmap.width, bitmap.height)
    if (width === bitmap.width && PLAIN.includes(file.type) && file.size <= PLAIN_BYTES) return await asDataUrl(file)
    const canvas = document.createElement('canvas')
    canvas.width = width
    canvas.height = height
    const draw = canvas.getContext('2d')
    if (!draw) throw new Error('浏览器不能处理图片')
    draw.fillStyle = 'white' // 透明的地方转成 JPEG 会变黑
    draw.fillRect(0, 0, width, height)
    draw.drawImage(bitmap, 0, 0, width, height)
    return canvas.toDataURL('image/jpeg', 0.9)
  } finally {
    bitmap.close()
  }
}
