// Proves the 401 interceptor (D-06, WEB-04, T-14-08):
//   - fires on the HTTP STATUS CODE alone
//   - NEVER calls response.json() on the 401 path (the body is text/plain)
//   - clears the in-memory token (onUnauthorized) and redirects to the
//     hard-coded '/sign-in?reason=session_expired'
//
// And proves the write methods (D-10, T-15-15) route through the SAME request()
// so the 401 interceptor runs IDENTICALLY for post/del/patch, that del handles a
// 204 No Content without calling response.json(), and that post sends a JSON body
// with the Content-Type header while a 409 surfaces an ApiResponseError.
//
// Session-auth additions (19-06, T-19-06-XSS/CSRF): every request carries
// `credentials: 'same-origin'` so the httpOnly session cookie is sent; unsafe
// methods (POST/PUT/PATCH/DELETE) attach `X-CSRF-Token` from getCsrfToken() while
// safe methods (GET/HEAD) do NOT — the session id is never read by JS.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import {
  ApiResponseError,
  AuthError,
  configureClient,
  del,
  get,
  NetworkError,
  patch,
  post,
  put,
} from '@/api/client'

// Shared default deps so each configureClient() call supplies every collaborator
// (getCsrfToken was added in 19-06). Individual tests override fields as needed.
function wire(overrides: Partial<Parameters<typeof configureClient>[0]> = {}): void {
  configureClient({
    getToken: () => null,
    getCsrfToken: () => null,
    onUnauthorized: () => {},
    redirectToSignIn: () => {},
    ...overrides,
  })
}

describe('api client — 401 interceptor', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('on 401: signs out, redirects to the session-expired sign-in, and throws AuthError', async () => {
    const onUnauthorized = vi.fn()
    const redirectToSignIn = vi.fn()
    wire({ getToken: () => 'lethe_pat_x', onUnauthorized, redirectToSignIn })

    // 401 body is text/plain — exactly as the gateway returns.
    const response = new Response('401 Unauthorized\n', {
      status: 401,
      headers: { 'Content-Type': 'text/plain; charset=utf-8' },
    })
    // Spy on json() so we can assert it is NEVER invoked on the 401 path; if it
    // were called it would throw (a real text/plain body is not JSON anyway).
    const jsonSpy = vi.spyOn(response, 'json').mockImplementation(() => {
      throw new Error('response.json() must NOT be called on a 401')
    })
    vi.stubGlobal('fetch', vi.fn(async () => response))

    await expect(get('/api/v1/me')).rejects.toBeInstanceOf(AuthError)

    expect(jsonSpy).not.toHaveBeenCalled()
    expect(onUnauthorized).toHaveBeenCalledOnce()
    expect(redirectToSignIn).toHaveBeenCalledOnce()
  })

  it('redirect target is the hard-coded session_expired literal (no open redirect)', async () => {
    const pushed: string[] = []
    // Mirror main.ts: redirectToSignIn pushes the hard-coded literal.
    wire({ redirectToSignIn: () => pushed.push('/sign-in?reason=session_expired') })

    vi.stubGlobal(
      'fetch',
      vi.fn(async () => new Response('401 Unauthorized\n', { status: 401 })),
    )

    await expect(get('/api/v1/anything')).rejects.toBeInstanceOf(AuthError)
    expect(pushed).toEqual(['/sign-in?reason=session_expired'])
  })

  it('attaches the Bearer PAT header on a successful call when a token is configured', async () => {
    let captured: Headers | undefined
    wire({ getToken: () => 'lethe_pat_bearer' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        captured = new Headers(init?.headers)
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    await get('/api/v1/me')
    expect(captured?.get('Authorization')).toBe('Bearer lethe_pat_bearer')
  })
})

// Session-auth credentialed fetch + double-submit CSRF (19-06, T-19-06-XSS/CSRF).
// Every request must send the httpOnly session cookie (`credentials: 'same-origin'`),
// and unsafe methods must echo the JS-readable CSRF token via `X-CSRF-Token` while
// safe methods must NOT. The session id itself is never read by JS.
describe('api client — credentialed fetch + CSRF header', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('sends credentials: same-origin on every request (so the httpOnly session cookie rides along)', async () => {
    let capturedInit: RequestInit | undefined
    wire()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        capturedInit = init
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    await get('/api/v1/me')
    expect(capturedInit?.credentials).toBe('same-origin')
  })

  it('attaches X-CSRF-Token on POST when a CSRF token is held', async () => {
    let captured: Headers | undefined
    wire({ getCsrfToken: () => 'csrf_tok_xyz' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        captured = new Headers(init?.headers)
        return new Response(JSON.stringify({ id: 'x' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    await post('/api/v1/repos', { path: 'team/app' })
    expect(captured?.get('X-CSRF-Token')).toBe('csrf_tok_xyz')
  })

  it('attaches X-CSRF-Token on PATCH, PUT, and DELETE (every unsafe method)', async () => {
    const seen: Record<string, string | null> = {}
    wire({ getCsrfToken: () => 'csrf_tok_xyz' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        seen[init?.method ?? '?'] = new Headers(init?.headers).get('X-CSRF-Token')
        return new Response(null, { status: 204 })
      }),
    )

    await patch('/api/v1/repos/r1', { upstream: 'https://x/y.git' })
    await put('/api/v1/repos/r1/letheignore', { patterns: [] })
    await del('/api/v1/repos/r1')

    expect(seen.PATCH).toBe('csrf_tok_xyz')
    expect(seen.PUT).toBe('csrf_tok_xyz')
    expect(seen.DELETE).toBe('csrf_tok_xyz')
  })

  it('does NOT attach X-CSRF-Token on safe methods (GET)', async () => {
    let captured: Headers | undefined
    wire({ getCsrfToken: () => 'csrf_tok_xyz' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        captured = new Headers(init?.headers)
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    await get('/api/v1/me')
    expect(captured?.has('X-CSRF-Token')).toBe(false)
  })

  it('omits X-CSRF-Token on an unsafe method when no CSRF token is held (pre-login)', async () => {
    let captured: Headers | undefined
    wire({ getCsrfToken: () => null })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        captured = new Headers(init?.headers)
        return new Response(JSON.stringify({ ok: true }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    await post('/api/v1/auth/login', { email: 'a', password: 'b', tenant: 'c' })
    expect(captured?.has('X-CSRF-Token')).toBe(false)
  })
})

describe('api client — write methods (post/del/patch)', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('post on 401: signs out, redirects, throws AuthError, and never calls json() on the 401', async () => {
    const onUnauthorized = vi.fn()
    const redirectToSignIn = vi.fn()
    wire({ getToken: () => 'lethe_pat_x', onUnauthorized, redirectToSignIn })

    const response = new Response('401 Unauthorized\n', {
      status: 401,
      headers: { 'Content-Type': 'text/plain; charset=utf-8' },
    })
    const jsonSpy = vi.spyOn(response, 'json').mockImplementation(() => {
      throw new Error('response.json() must NOT be called on a 401')
    })
    vi.stubGlobal('fetch', vi.fn(async () => response))

    await expect(post('/api/v1/repos', { path: 'team/app' })).rejects.toBeInstanceOf(AuthError)

    expect(jsonSpy).not.toHaveBeenCalled()
    expect(onUnauthorized).toHaveBeenCalledOnce()
    expect(redirectToSignIn).toHaveBeenCalledOnce()
  })

  it('post sends method POST, Content-Type application/json, and the stringified body', async () => {
    let capturedInit: RequestInit | undefined
    wire({ getToken: () => 'lethe_pat_bearer' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        capturedInit = init
        return new Response(JSON.stringify({ id: 'repo_1' }), {
          status: 201,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    const body = { path: 'team/app', upstream: 'https://example.com/app.git' }
    const result = await post<{ id: string }>('/api/v1/repos', body)

    expect(result).toEqual({ id: 'repo_1' })
    expect(capturedInit?.method).toBe('POST')
    expect(new Headers(capturedInit?.headers).get('Content-Type')).toBe('application/json')
    expect(capturedInit?.body).toBe(JSON.stringify(body))
  })

  it('del on 204 No Content resolves to void WITHOUT calling response.json()', async () => {
    wire({ getToken: () => 'lethe_pat_bearer' })

    // 204 has an empty body — calling json() would throw.
    const response = new Response(null, { status: 204 })
    const jsonSpy = vi.spyOn(response, 'json').mockImplementation(() => {
      throw new Error('response.json() must NOT be called on an empty 204')
    })
    let capturedInit: RequestInit | undefined
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        capturedInit = init
        return response
      }),
    )

    await expect(del('/api/v1/repos/repo_1')).resolves.toBeUndefined()
    expect(jsonSpy).not.toHaveBeenCalled()
    // DELETE carries no body and no Content-Type.
    expect(capturedInit?.method).toBe('DELETE')
    expect(capturedInit?.body).toBeUndefined()
    expect(new Headers(capturedInit?.headers).get('Content-Type')).toBeNull()
  })

  it('del on a non-204 success (200) resolves to void WITHOUT calling response.json() (WR-01)', async () => {
    wire({ getToken: () => 'lethe_pat_bearer' })

    // A proxy that rewrites 204->200 leaves an empty body — json() would throw.
    const response = new Response(null, { status: 200 })
    const jsonSpy = vi.spyOn(response, 'json').mockImplementation(() => {
      throw new Error('response.json() must NOT be called on a DELETE success')
    })
    vi.stubGlobal('fetch', vi.fn(async () => response))

    await expect(del('/api/v1/repos/repo_1')).resolves.toBeUndefined()
    expect(jsonSpy).not.toHaveBeenCalled()
  })

  it('post on 409 parses the { error } envelope into ApiResponseError(status, message)', async () => {
    wire({ getToken: () => 'lethe_pat_bearer' })
    vi.stubGlobal(
      'fetch',
      vi.fn(
        async () =>
          new Response(JSON.stringify({ error: 'repository path already exists' }), {
            status: 409,
            headers: { 'Content-Type': 'application/json' },
          }),
      ),
    )

    await expect(post('/api/v1/repos', { path: 'team/dup' })).rejects.toMatchObject({
      name: 'ApiResponseError',
      status: 409,
      message: 'repository path already exists',
    })
    await expect(post('/api/v1/repos', { path: 'team/dup' })).rejects.toBeInstanceOf(
      ApiResponseError,
    )
  })

  it('patch routes through the same request and sends a JSON body', async () => {
    let capturedInit: RequestInit | undefined
    wire({ getToken: () => 'lethe_pat_bearer' })
    vi.stubGlobal(
      'fetch',
      vi.fn(async (_input: RequestInfo | URL, init?: RequestInit) => {
        capturedInit = init
        return new Response(JSON.stringify({ id: 'repo_1' }), {
          status: 200,
          headers: { 'Content-Type': 'application/json' },
        })
      }),
    )

    const body = { upstream: 'https://example.com/new.git' }
    await patch<{ id: string }>('/api/v1/repos/repo_1', body)
    expect(capturedInit?.method).toBe('PATCH')
    expect(capturedInit?.body).toBe(JSON.stringify(body))
  })
})

// 5xx classification (D-05): 502 (upstream unavailable) is split out as a
// distinct ApiResponseError(502) so ErrorState can render the "upstream
// unavailable + retry" full-page state, while every other 5xx stays a generic
// NetworkError. The 502 message is a hard-coded sanitized literal — no body is
// parsed on that path (T-18-03-IE2), and the load-bearing 401 interceptor stays
// byte-stable (re-asserted, T-18-03-T).
describe('api client — 5xx classification (502 distinct from generic 5xx)', () => {
  beforeEach(() => {
    vi.restoreAllMocks()
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  it('on 502: throws ApiResponseError with status 502 (NOT NetworkError) and never parses the body', async () => {
    wire({ getToken: () => 'lethe_pat_bearer' })

    // A 502 from the gateway may carry an upstream error body; we must NOT read it.
    const response = new Response('upstream timed out: dial tcp 10.0.0.1:443', {
      status: 502,
      headers: { 'Content-Type': 'text/plain; charset=utf-8' },
    })
    const jsonSpy = vi.spyOn(response, 'json').mockImplementation(() => {
      throw new Error('response.json() must NOT be called on the 502 path')
    })
    vi.stubGlobal('fetch', vi.fn(async () => response))

    const err = await get('/api/v1/repos').catch((e) => e)
    expect(err).toBeInstanceOf(ApiResponseError)
    expect((err as ApiResponseError).status).toBe(502)
    // Sanitized literal — no upstream detail leaks through.
    expect((err as ApiResponseError).message).toBe(
      'The upstream repository is unavailable. Try again shortly.',
    )
    expect(jsonSpy).not.toHaveBeenCalled()
  })

  it('on 500: STILL throws the generic NetworkError (the 5xx path is unchanged for non-502)', async () => {
    wire({ getToken: () => 'lethe_pat_bearer' })
    vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 500 })))

    await expect(get('/api/v1/repos')).rejects.toBeInstanceOf(NetworkError)
  })

  it('on 503: STILL throws the generic NetworkError (only 502 is split out)', async () => {
    wire({ getToken: () => 'lethe_pat_bearer' })
    vi.stubGlobal('fetch', vi.fn(async () => new Response(null, { status: 503 })))

    await expect(get('/api/v1/repos')).rejects.toBeInstanceOf(NetworkError)
  })

  it('on 401 (re-asserted byte-stability): bounces, throws AuthError, never parses the body — even with the 502 branch present', async () => {
    const onUnauthorized = vi.fn()
    const redirectToSignIn = vi.fn()
    wire({ getToken: () => 'lethe_pat_x', onUnauthorized, redirectToSignIn })

    const response = new Response('401 Unauthorized\n', {
      status: 401,
      headers: { 'Content-Type': 'text/plain; charset=utf-8' },
    })
    const jsonSpy = vi.spyOn(response, 'json').mockImplementation(() => {
      throw new Error('response.json() must NOT be called on a 401')
    })
    vi.stubGlobal('fetch', vi.fn(async () => response))

    await expect(get('/api/v1/me')).rejects.toBeInstanceOf(AuthError)
    expect(jsonSpy).not.toHaveBeenCalled()
    expect(onUnauthorized).toHaveBeenCalledOnce()
    expect(redirectToSignIn).toHaveBeenCalledOnce()
  })
})
