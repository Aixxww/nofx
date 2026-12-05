import { describe, it, expect, vi } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import { PromptSectionsEditor } from './PromptSectionsEditor'

describe('PromptSectionsEditor', () => {
  it('emits per-section edits and reset clears back to the built-in default', () => {
    const onChange = vi.fn()
    render(
      <PromptSectionsEditor
        sections={{ role_definition: 'Custom role text' }}
        onChange={onChange}
        promptLanguage="en"
        onPromptLanguageChange={() => {}}
        language="en"
      />
    )
    // The customized section is badged; expanding it shows the text.
    expect(screen.getByText('Customized')).toBeTruthy()
    fireEvent.click(screen.getByText('Role definition'))
    const area = screen.getByDisplayValue('Custom role text')
    fireEvent.change(area, { target: { value: 'Edited role' } })
    expect(onChange).toHaveBeenLastCalledWith({ role_definition: 'Edited role' })

    // Reset emits an empty section (engine falls back to canonical text).
    fireEvent.click(screen.getByText('Reset'))
    expect(onChange).toHaveBeenLastCalledWith({ role_definition: '' })
  })

  it('warns honestly when the strategy language is Chinese', () => {
    render(
      <PromptSectionsEditor
        sections={{}}
        onChange={() => {}}
        promptLanguage="zh"
        onPromptLanguageChange={() => {}}
        language="en"
      />
    )
    expect(screen.getByText(/ignores custom sections/)).toBeTruthy()
  })
})
