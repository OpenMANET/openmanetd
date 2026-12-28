import { afterEach, describe, expect, it, vi } from 'vitest';
import { cleanup, fireEvent, render, screen } from '@testing-library/react';
import ToggleRow from '../../components/ToggleRow.jsx';

function renderRow(overrides = {}) {
  const props = { label: 'Hardware acceleration', checked: false, onChange: vi.fn(), ...overrides };
  return { ...render(<ToggleRow {...props} />), props };
}

afterEach(() => { cleanup(); vi.restoreAllMocks(); });

describe('ToggleRow', () => {
  it('names the switch after its label and reports the next value on click', () => {
    const { props } = renderRow();
    const toggle = screen.getByRole('switch', { name: 'Hardware acceleration' });
    expect(toggle).toHaveAttribute('aria-checked', 'false');
    expect(toggle).toHaveTextContent('Off');
    expect(toggle.classList.contains('on')).toBe(false);
    fireEvent.click(toggle);
    expect(props.onChange).toHaveBeenCalledExactlyOnceWith(true);
  });

  it('shows the on state and its hint, and turns off on click', () => {
    const { props } = renderRow({ checked: true, hint: 'Turn off to select 1440p.' });
    const toggle = screen.getByRole('switch');
    expect(toggle).toHaveAttribute('aria-checked', 'true');
    expect(toggle).toHaveTextContent('On');
    expect(toggle.classList.contains('on')).toBe(true);
    expect(screen.getByText('Turn off to select 1440p.')).toBeVisible();
    expect(toggle).toHaveAccessibleDescription('Turn off to select 1440p.');
    fireEvent.click(toggle);
    expect(props.onChange).toHaveBeenCalledExactlyOnceWith(false);
  });

  it('treats a missing value as off and ignores clicks while disabled', () => {
    const { props, container } = renderRow({ checked: undefined, disabled: true });
    const toggle = screen.getByRole('switch');
    expect(toggle).toHaveAttribute('aria-checked', 'false');
    expect(toggle).toBeDisabled();
    expect(container.querySelector('.lat-hint')).toBeNull();
    expect(toggle).not.toHaveAttribute('aria-describedby');
    fireEvent.click(toggle);
    expect(props.onChange).not.toHaveBeenCalled();
  });
});
