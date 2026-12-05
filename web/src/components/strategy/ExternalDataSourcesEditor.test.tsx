import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import {
  ExternalDataSourcesEditor,
  isSecretHeaderName,
} from './ExternalDataSourcesEditor'
import type { ExternalDataSource } from '../../types/strategy'

describe('isSecretHeaderName', () => {
  it('flags credential-like header names only', () => {
    for (const name of [
      'Authorization',
      'X-Api-Key',
      'api_key',
      'X-Auth-Token',
      'Client-Secret',
      'Cookie',
    ]) {
      expect(isSecretHeaderName(name)).toBe(true)
    }
    for (const name of ['Accept', 'Content-Type', 'X-Region', 'User-Agent']) {
      expect(isSecretHeaderName(name)).toBe(false)
    }
  })
})

describe('ExternalDataSourcesEditor secret masking', () => {
  const loaded: ExternalDataSource[] = [
    {
      name: 'fear_greed',
      type: 'api',
      url: 'https://example.com/fng',
      method: 'GET',
      headers: { Authorization: 'Bearer REAL-SECRET-123', Accept: 'application/json' },
    },
  ]

  it('never renders the secret value, and re-emits it untouched on save', () => {
    const onChange = vi.fn()
    const { container } = render(
      <ExternalDataSourcesEditor
        initialSources={loaded}
        onChange={onChange}
        language="en"
      />
    )
    // The real secret must not appear anywhere in the DOM.
    expect(container.innerHTML).not.toContain('REAL-SECRET-123')
    expect(screen.queryByDisplayValue('REAL-SECRET-123')).toBeNull()

    // Edit an unrelated field: the emitted config must still carry the
    // original secret (preserved, not the mask, not empty).
    fireEvent.change(screen.getByPlaceholderText('fear_greed_index'), {
      target: { value: 'fear_greed_v2' },
    })
    expect(onChange).toHaveBeenCalled()
    const emitted = onChange.mock.calls.at(-1)![0] as ExternalDataSource[]
    expect(emitted[0].name).toBe('fear_greed_v2')
    expect(emitted[0].headers?.Authorization).toBe('Bearer REAL-SECRET-123')
    expect(emitted[0].headers?.Accept).toBe('application/json')
  })

  it('emits the replacement when the user types a new secret', () => {
    const onChange = vi.fn()
    render(
      <ExternalDataSourcesEditor
        initialSources={loaded}
        onChange={onChange}
        language="en"
      />
    )
    const secretInput = screen.getByPlaceholderText('••••••••')
    fireEvent.focus(secretInput) // clears the mask sentinel
    fireEvent.change(secretInput, { target: { value: 'Bearer NEW-SECRET' } })
    const emitted = onChange.mock.calls.at(-1)![0] as ExternalDataSource[]
    expect(emitted[0].headers?.Authorization).toBe('Bearer NEW-SECRET')
  })

  it('round-trips the disable toggle as the struct field', () => {
    const onChange = vi.fn()
    render(
      <ExternalDataSourcesEditor
        initialSources={loaded}
        onChange={onChange}
        language="en"
      />
    )
    fireEvent.click(screen.getByLabelText('Enabled'))
    const emitted = onChange.mock.calls.at(-1)![0] as ExternalDataSource[]
    expect(emitted[0].disabled).toBe(true)
  })
})
