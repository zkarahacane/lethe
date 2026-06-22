// Theme-preference store (D-14).
//
// NOTE ON STORAGE: the theme preference MAY use localStorage — this is EXPLICITLY
// allowed (UI-SPEC §Design System). The localStorage ban (D-09, WEB-03) applies
// ONLY to the PAT, which lives in the auth-store closure. This store never touches
// any token.
//
// Behavior: defaults to dark; honors `prefers-color-scheme` ONLY when no stored
// preference exists; applies `data-theme` on the document root and re-applies on
// load.

import { ref } from 'vue'
import { defineStore } from 'pinia'

export type Theme = 'dark' | 'light'

const STORAGE_KEY = 'lethe.theme'

function readStoredTheme(): Theme | null {
  try {
    const value = localStorage.getItem(STORAGE_KEY)
    return value === 'dark' || value === 'light' ? value : null
  } catch {
    // localStorage may be unavailable (private mode / SSR-less env) — fall back.
    return null
  }
}

function systemPrefersLight(): boolean {
  return (
    typeof window !== 'undefined' &&
    typeof window.matchMedia === 'function' &&
    window.matchMedia('(prefers-color-scheme: light)').matches
  )
}

/** Resolve the initial theme: stored preference wins; else system; else dark. */
function resolveInitialTheme(): Theme {
  const stored = readStoredTheme()
  if (stored !== null) {
    return stored
  }
  return systemPrefersLight() ? 'light' : 'dark'
}

function applyTheme(theme: Theme): void {
  if (typeof document !== 'undefined') {
    document.documentElement.setAttribute('data-theme', theme)
  }
}

export const useThemeStore = defineStore('theme', () => {
  const theme = ref<Theme>(resolveInitialTheme())

  function setTheme(next: Theme): void {
    theme.value = next
    applyTheme(next)
    try {
      localStorage.setItem(STORAGE_KEY, next)
    } catch {
      // Persisting the preference is best-effort; the in-memory value still holds.
    }
  }

  function toggle(): void {
    setTheme(theme.value === 'dark' ? 'light' : 'dark')
  }

  /** Apply the resolved theme to the document root (called on boot). */
  function applyOnBoot(): void {
    applyTheme(theme.value)
  }

  return { theme, setTheme, toggle, applyOnBoot }
})
