// SPDX-License-Identifier: Apache-2.0
import { Component, type ReactNode } from 'react'
import { Callout } from './basic.tsx'

/** 一个页面出错时，导航和其他页面仍然能用。 */
export class ErrorBoundary extends Component<{ children: ReactNode }, { error?: Error }> {
  override state: { error?: Error } = {}
  static getDerivedStateFromError(error: Error) {
    return { error }
  }
  override render() {
    if (!this.state.error) return this.props.children
    return (
      <Callout tone="critical" title="这个页面显示出错">
        <p>推理和部署不受影响。可以刷新页面重试；仍出错时，请把下面的信息反馈给我们。</p>
        <pre className="mt">{this.state.error.message}</pre>
      </Callout>
    )
  }
}
