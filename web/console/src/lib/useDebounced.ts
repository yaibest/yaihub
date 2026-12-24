// SPDX-License-Identifier: Apache-2.0
import { useEffect, useState } from 'react'

/** 停止变化 ms 毫秒后才更新，用于边填边请求。 */
export function useDebounced<T>(value: T, ms = 400): T {
  const [settled, setSettled] = useState(value)
  useEffect(() => {
    const timer = setTimeout(() => setSettled(value), ms)
    return () => clearTimeout(timer)
  }, [value, ms])
  return settled
}
