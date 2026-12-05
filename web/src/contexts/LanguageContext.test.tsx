import { fireEvent, render, screen } from '@testing-library/react'
import { beforeEach, describe, expect, it } from 'vitest'
import { LanguageProvider, useLanguage } from './LanguageContext'
import type { Language } from '../i18n/translations'

function LanguageProbe() {
  const { language, setLanguage } = useLanguage()
  return (
    <div>
      <span>{language}</span>
      {(['en', 'zh', 'id'] as Language[]).map((code) => (
        <button key={code} onClick={() => setLanguage(code)}>
          {`pick-${code}`}
        </button>
      ))}
    </div>
  )
}

describe('language selection', () => {
  beforeEach(() => localStorage.clear())

  it('defaults to English when nothing is stored', () => {
    render(
      <LanguageProvider>
        <LanguageProbe />
      </LanguageProvider>
    )

    expect(screen.getByText('en')).toBeTruthy()
  })

  it('honors a previously stored locale', () => {
    localStorage.setItem('language', 'zh')

    render(
      <LanguageProvider>
        <LanguageProbe />
      </LanguageProvider>
    )

    expect(screen.getByText('zh')).toBeTruthy()
  })

  it('falls back to English for an unsupported stored value', () => {
    localStorage.setItem('language', 'fr')

    render(
      <LanguageProvider>
        <LanguageProbe />
      </LanguageProvider>
    )

    expect(screen.getByText('en')).toBeTruthy()
  })

  it('applies a new selection immediately and persists it', () => {
    render(
      <LanguageProvider>
        <LanguageProbe />
      </LanguageProvider>
    )

    fireEvent.click(screen.getByRole('button', { name: 'pick-id' }))

    expect(screen.getByText('id')).toBeTruthy()
    expect(localStorage.getItem('language')).toBe('id')
  })
})
