// SPDX-License-Identifier: Apache-2.0
import * as React from "react"

const QUERY = "(max-width: 767px)"

function subscribe(onChange: () => void) {
  const mql = window.matchMedia(QUERY)
  mql.addEventListener("change", onChange)
  return () => mql.removeEventListener("change", onChange)
}

export const useIsMobile = () => React.useSyncExternalStore(subscribe, () => window.matchMedia(QUERY).matches)
