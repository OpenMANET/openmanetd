import { afterEach, describe, expect, it } from 'vitest';
import { cleanup, render, screen } from '@testing-library/react';
import Stepper from '../../components/Stepper.jsx';

afterEach(cleanup);

describe('Stepper', () => {
  it('marks done, current and future steps', () => {
    render(<Stepper steps={['One', 'Two', 'Three']} currentIndex={1} />);
    const items = screen.getAllByRole('listitem');
    expect(items[0]).toHaveTextContent('✓');
    expect(items[0].classList.contains('stepper-done')).toBe(true);
    expect(items[1]).toHaveAttribute('aria-current', 'step');
    expect(items[1]).toHaveTextContent('2');
    expect(items[2].classList.contains('stepper-future')).toBe(true);
    expect(items[2]).not.toHaveAttribute('aria-current');
  });

  it('hides labels on mobile unless asked to keep them', () => {
    const { container, rerender } = render(<Stepper steps={['One']} currentIndex={0} />);
    expect(container.querySelector('.stepper').classList.contains('stepper-labels')).toBe(false);
    rerender(<Stepper steps={['One']} currentIndex={0} labelsOnMobile />);
    expect(container.querySelector('.stepper').classList.contains('stepper-labels')).toBe(true);
  });
});
