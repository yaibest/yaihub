// SPDX-License-Identifier: Apache-2.0
// 标明服务会把请求发到公司外面。界面上凡是能选服务、看服务的地方都用它。
import { Note } from './basic.tsx'
import { WARN } from './status.tsx'

export const OUTSIDE = '会发到外部'

export const OutsideTag = () => <span className="tag" title="请求可能会发给公司外面的模型服务">{OUTSIDE}</span>

export const OutsideNote = ({ service }: { service: { external?: boolean } }) =>
  service.external ? <div className="mb-4"><Note status={WARN}>{OUTSIDE}：这个服务可能把请求交给公司外面的模型服务处理。不能外传的内容，不要发给它。</Note></div> : null
