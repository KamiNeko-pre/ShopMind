import axios from 'axios'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  ACCESS_TOKEN_KEY,
  REFRESH_TOKEN_KEY,
  apiClient,
  clearTokens,
  setTokens,
} from './client'

describe('auth token refresh in apiClient', () => {
  const originalAdapter = apiClient.defaults.adapter

  beforeEach(() => {
    localStorage.clear()
    vi.restoreAllMocks()
  })

  afterEach(() => {
    localStorage.clear()
    apiClient.defaults.adapter = originalAdapter
    vi.restoreAllMocks()
  })

  it('setTokens preserves existing refresh token when refreshToken is omitted', () => {
    setTokens('access-1', 'refresh-1')
    setTokens('access-2')

    expect(localStorage.getItem(ACCESS_TOKEN_KEY)).toBe('access-2')
    expect(localStorage.getItem(REFRESH_TOKEN_KEY)).toBe('refresh-1')
  })

  it('401 single-token refresh updates access_token without overwriting goshop_refresh_token', async () => {
    setTokens('expired-access', 'valid-refresh')

    const postSpy = vi.spyOn(axios, 'post').mockResolvedValueOnce({
      data: {
        result: {
          access_token: 'fresh-access',
        },
      },
    })

    let attempt = 0
    apiClient.defaults.adapter = async (config) => {
      attempt += 1
      if (attempt === 1) {
        throw new axios.AxiosError(
          'Unauthorized',
          'ERR_BAD_REQUEST',
          config,
          undefined,
          {
            status: 401,
            statusText: 'Unauthorized',
            headers: {},
            config,
            data: {},
          }
        )
      }
      return {
        status: 200,
        statusText: 'OK',
        headers: {},
        config,
        data: { result: { ok: true } },
      }
    }

    const res = await apiClient.get('/orders')

    expect(res.data.result.ok).toBe(true)
    expect(postSpy).toHaveBeenCalledTimes(1)
    expect(postSpy).toHaveBeenCalledWith(
      '/api/v1/auth/refresh',
      {},
      expect.objectContaining({
        headers: expect.objectContaining({
          Authorization: 'Bearer valid-refresh',
        }),
      })
    )
    expect(localStorage.getItem(ACCESS_TOKEN_KEY)).toBe('fresh-access')
    expect(localStorage.getItem(REFRESH_TOKEN_KEY)).toBe('valid-refresh')
  })

  it('queues concurrent 401 requests into a single refresh call and preserves refresh token', async () => {
    setTokens('expired-access', 'valid-refresh')

    let resolveRefresh!: (value: unknown) => void
    const refreshPromise = new Promise((resolve) => {
      resolveRefresh = resolve
    })
    const postSpy = vi.spyOn(axios, 'post').mockReturnValueOnce(refreshPromise as never)

    const seenAuthHeaders: string[] = []
    apiClient.defaults.adapter = async (config) => {
      const auth = String(config.headers?.Authorization ?? '')
      seenAuthHeaders.push(auth)
      if (auth === 'Bearer expired-access') {
        throw new axios.AxiosError(
          'Unauthorized',
          'ERR_BAD_REQUEST',
          config,
          undefined,
          {
            status: 401,
            statusText: 'Unauthorized',
            headers: {},
            config,
            data: {},
          }
        )
      }
      return {
        status: 200,
        statusText: 'OK',
        headers: {},
        config,
        data: { result: { url: config.url } },
      }
    }

    const req1 = apiClient.get('/orders/1')
    const req2 = apiClient.get('/orders/2')

    // Let both requests hit 401 before resolving refresh
    await new Promise((r) => setTimeout(r, 10))
    resolveRefresh({
      data: {
        result: {
          access_token: 'queued-fresh-access',
        },
      },
    })

    const [res1, res2] = await Promise.all([req1, req2])

    expect(res1.data.result.url).toBe('/orders/1')
    expect(res2.data.result.url).toBe('/orders/2')
    expect(postSpy).toHaveBeenCalledTimes(1)
    expect(seenAuthHeaders).toEqual([
      'Bearer expired-access',
      'Bearer expired-access',
      'Bearer queued-fresh-access',
      'Bearer queued-fresh-access',
    ])
    expect(localStorage.getItem(ACCESS_TOKEN_KEY)).toBe('queued-fresh-access')
    expect(localStorage.getItem(REFRESH_TOKEN_KEY)).toBe('valid-refresh')
    clearTokens()
  })
})
