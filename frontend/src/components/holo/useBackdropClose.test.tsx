import { describe, it, expect, vi } from 'vitest'
import { fireEvent, render, screen } from '@testing-library/react'
import { HoloModal } from './holo'
import { Wizard } from './Wizard'

const dialogs = {
  HoloModal: (onClose: () => void) => (
    <HoloModal open onClose={onClose}>
      <input aria-label="field" />
    </HoloModal>
  ),
  Wizard: (onClose: () => void) => (
    <Wizard steps={[{ label: 'One', content: <input aria-label="field" /> }]} onClose={onClose} onFinish={() => {}} />
  ),
}

// The browser reports the click of a press-and-release pair that spans the
// dialog edge on the common ancestor: the backdrop.
function gesture(from: Element, to: Element, clickOn: Element) {
  fireEvent.mouseDown(from)
  fireEvent.mouseUp(to)
  fireEvent.click(clickOn)
}

describe.each(Object.entries(dialogs))('%s backdrop', (_name, dialog) => {
  function setup() {
    const onClose = vi.fn()
    render(dialog(onClose))
    const backdrop = document.querySelector('.holo-overlay')!
    return { onClose, backdrop, field: screen.getByLabelText('field') }
  }

  it('closes on a click on the backdrop', () => {
    const { onClose, backdrop } = setup()
    gesture(backdrop, backdrop, backdrop)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('stays open when a drag starts in a field and ends outside', () => {
    const { onClose, backdrop, field } = setup()
    gesture(field, backdrop, backdrop)
    expect(onClose).not.toHaveBeenCalled()
  })

  it('stays open when a drag starts outside and ends in the dialog', () => {
    const { onClose, backdrop, field } = setup()
    gesture(backdrop, field, backdrop)
    expect(onClose).not.toHaveBeenCalled()
  })

  it('forgets an earlier press once a click inside the dialog is over', () => {
    const { onClose, backdrop, field } = setup()
    gesture(field, field, field)
    fireEvent.click(backdrop)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('still closes on a later backdrop click', () => {
    const { onClose, backdrop, field } = setup()
    gesture(field, backdrop, backdrop)
    gesture(backdrop, backdrop, backdrop)
    expect(onClose).toHaveBeenCalledTimes(1)
  })
})
