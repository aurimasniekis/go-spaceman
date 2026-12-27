import { createStore, useSelector } from '@tanstack/react-store'

/**
 * The warning central gives only when a source is created or its mode changes (no https public address). It is kept in
 * the browser until it is dismissed, so closing a dialog or reloading does not lose it. It holds no secret.
 */
const STORAGE_KEY = 'spaceman.webhookWarnings.v1'

function load(): Record<string, string> {
  try {
    const v: unknown = JSON.parse(window.localStorage.getItem(STORAGE_KEY) ?? '{}')
    return v && typeof v === 'object' && !Array.isArray(v) ? (v as Record<string, string>) : {}
  } catch {
    return {}
  }
}

export const warnings = createStore<Record<string, string>>(typeof window === 'undefined' ? {} : load())

warnings.subscribe((v) => {
  try {
    window.localStorage.setItem(STORAGE_KEY, JSON.stringify(v))
  } catch {
    // storage unavailable: the warning lasts for this page only
  }
})

export const setWarning = (id: string, warning: string | undefined) =>
  warnings.setState((all) => {
    const next = { ...all }
    if (warning) next[id] = warning
    else delete next[id]
    return next
  })

export const useWarning = (id: string): string | undefined => useSelector(warnings, (all) => all[id])
