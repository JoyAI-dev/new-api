/*
Copyright (C) 2023-2026 QuantumNous

This program is free software: you can redistribute it and/or modify
it under the terms of the GNU Affero General Public License as
published by the Free Software Foundation, either version 3 of the
License, or (at your option) any later version.

This program is distributed in the hope that it will be useful,
but WITHOUT ANY WARRANTY; without even the implied warranty of
MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
GNU Affero General Public License for more details.

You should have received a copy of the GNU Affero General Public License
along with this program. If not, see <https://www.gnu.org/licenses/>.

For commercial licensing, please contact support@quantumnous.com
*/
import { useCallback, useEffect, useRef, useState } from 'react'

import { getPerformanceConcurrency } from '@/features/performance-metrics/api'
import type { ConcurrencyData } from '@/features/performance-metrics/types'

export const CONCURRENCY_POLL_INTERVAL_MS = 5_000

type Fetcher = () => Promise<ConcurrencyData>

function getErrorStatus(error: unknown): number | undefined {
  if (typeof error !== 'object' || error === null || !('response' in error)) {
    return undefined
  }
  const response: unknown = error.response
  if (typeof response !== 'object' || response === null || !('status' in response)) {
    return undefined
  }
  const status: unknown = response.status
  return typeof status === 'number' ? status : undefined
}

export function useConcurrency(
  intervalMs: number = CONCURRENCY_POLL_INTERVAL_MS,
  fetcher: Fetcher = getPerformanceConcurrency
) {
  const [data, setData] = useState<ConcurrencyData | null>(null)
  const [lastUpdated, setLastUpdated] = useState<Date | null>(null)
  const [forbidden, setForbidden] = useState(false)
  const fetcherRef = useRef(fetcher)

  const load = useCallback(async () => {
    fetcherRef.current = fetcher
    try {
      const result = await fetcherRef.current()
      setData(result)
      setLastUpdated(new Date())
    } catch (error) {
      const status = getErrorStatus(error)
      if (status === 401 || status === 403) {
        setForbidden(true)
      }
    }
  }, [fetcher])

  useEffect(() => {
    if (forbidden) return
    void load()
    let timer: number | undefined

    const start = () => {
      if (timer !== undefined) return
      timer = window.setInterval(() => void load(), intervalMs)
    }
    const stop = () => {
      if (timer !== undefined) {
        window.clearInterval(timer)
        timer = undefined
      }
    }
    const onVisibilityChange = () => {
      if (document.hidden) {
        stop()
      } else {
        void load()
        start()
      }
    }

    if (!document.hidden) start()
    document.addEventListener('visibilitychange', onVisibilityChange)
    return () => {
      stop()
      document.removeEventListener('visibilitychange', onVisibilityChange)
    }
  }, [forbidden, intervalMs, load])

  return { data, lastUpdated, forbidden }
}
