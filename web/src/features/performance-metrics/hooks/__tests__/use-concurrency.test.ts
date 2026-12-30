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
import { renderHook, act } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { ConcurrencyData } from '@/features/performance-metrics/types'
import { useConcurrency } from '../use-concurrency'

const payload: ConcurrencyData = {
  success: true,
  data: { active_connections: 2, models: [] },
}

function setHidden(hidden: boolean) {
  Object.defineProperty(document, 'hidden', { value: hidden, configurable: true })
  document.dispatchEvent(new Event('visibilitychange'))
}

beforeEach(() => vi.useFakeTimers())
afterEach(() => {
  vi.useRealTimers()
  setHidden(false)
})

describe('useConcurrency', () => {
  it('fetches immediately and polls on the interval', async () => {
    const fetcher = vi.fn().mockResolvedValue(payload)
    const { result } = renderHook(() => useConcurrency(5_000, fetcher))
    await act(async () => {})
    expect(fetcher).toHaveBeenCalledTimes(1)
    expect(result.current.data).toEqual(payload)
    await act(async () => {
      vi.advanceTimersByTime(5_000)
    })
    expect(fetcher).toHaveBeenCalledTimes(2)
  })

  it('pauses polling while hidden and refetches on visibility', async () => {
    const fetcher = vi.fn().mockResolvedValue(payload)
    renderHook(() => useConcurrency(5_000, fetcher))
    await act(async () => {})
    act(() => setHidden(true))
    await act(async () => {
      vi.advanceTimersByTime(20_000)
    })
    expect(fetcher).toHaveBeenCalledTimes(1)
    act(() => setHidden(false))
    await act(async () => {})
    expect(fetcher).toHaveBeenCalledTimes(2)
  })

  it('hides on 403 and stops polling', async () => {
    const fetcher = vi.fn().mockRejectedValue({ response: { status: 403 } })
    const { result } = renderHook(() => useConcurrency(5_000, fetcher))
    await act(async () => {})
    expect(result.current.forbidden).toBe(true)
    await act(async () => {
      vi.advanceTimersByTime(20_000)
    })
    expect(fetcher).toHaveBeenCalledTimes(1)
  })

  it('does not hide on transient errors', async () => {
    const fetcher = vi
      .fn()
      .mockRejectedValueOnce({ response: { status: 500 } })
      .mockResolvedValue(payload)
    const { result } = renderHook(() => useConcurrency(5_000, fetcher))
    await act(async () => {})
    expect(result.current.forbidden).toBe(false)
    await act(async () => {
      vi.advanceTimersByTime(5_000)
    })
    expect(result.current.data).toEqual(payload)
  })
})
