// useCloneUrl — pure-helper unit tests (buildCloneCommand + hostFromPublicUrl).
//
// These cover the load-bearing security + format contract of the console's Clone
// affordance: the command always carries the literal <your-token> placeholder and
// the exact `git clone http://<slug>:<your-token>@<host>/<slug>/<repoPath>` shape.

import { describe, expect, it } from 'vitest'
import { buildCloneCommand, hostFromPublicUrl, TOKEN_PLACEHOLDER } from '@/composables/useCloneUrl'

describe('hostFromPublicUrl', () => {
  it('extracts host[:port] from an absolute URL', () => {
    expect(hostFromPublicUrl('https://gateway.lethe.example')).toBe('gateway.lethe.example')
    expect(hostFromPublicUrl('http://localhost:8081')).toBe('localhost:8081')
  })

  it('falls back to a best-effort strip for a non-parseable value', () => {
    expect(hostFromPublicUrl('gateway.lethe.example/x')).toBe('gateway.lethe.example')
  })

  it('returns an empty string for empty input', () => {
    expect(hostFromPublicUrl('')).toBe('')
  })
})

describe('buildCloneCommand', () => {
  it('builds the git clone command with slug, placeholder, host and repo path', () => {
    const cmd = buildCloneCommand({ host: 'gw.lethe.ch', slug: 'acme', repoPath: 'payments/api' })
    expect(cmd).toBe('git clone http://acme:<your-token>@gw.lethe.ch/acme/payments/api')
  })

  it('uses the literal <your-token> placeholder, never a real token', () => {
    const cmd = buildCloneCommand({ host: 'gw', slug: 'acme', repoPath: 'r' })
    expect(cmd).toContain(TOKEN_PLACEHOLDER)
    expect(cmd).toContain('<your-token>')
    expect(TOKEN_PLACEHOLDER).toBe('<your-token>')
  })

  it('returns an empty string when host or slug is missing (affordance hidden)', () => {
    expect(buildCloneCommand({ host: '', slug: 'acme', repoPath: 'r' })).toBe('')
    expect(buildCloneCommand({ host: 'gw', slug: '', repoPath: 'r' })).toBe('')
  })
})
