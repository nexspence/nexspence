import { describe, it, expect } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { MultiSelect } from './MultiSelect'

describe('MultiSelect scrolling', () => {
  function open() {
    render(<MultiSelect options={[{ value: 'a', label: 'alpha' }]} value={[]} onChange={() => {}} />)
    fireEvent.click(screen.getByText('— Select —'))
  }

  it('stays open while its own list scrolls', () => {
    open()
    fireEvent.scroll(screen.getByText('alpha').parentElement!)
    expect(screen.getByText('alpha')).toBeInTheDocument()
  })

  it('closes when the page scrolls', () => {
    open()
    fireEvent.scroll(window.document)
    expect(screen.queryByText('alpha')).not.toBeInTheDocument()
  })
})
