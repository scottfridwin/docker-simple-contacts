import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import { PersonList } from '../src/components/PersonList';
import type { Person } from '../src/types';

function makePerson(overrides: Partial<Person> = {}): Person {
  return {
    id: '1',
    first_name: 'Ada',
    middle_names: [],
    last_name: 'Lovelace',
    display_name: 'Ada Lovelace',
    emails: [],
    phone_numbers: [],
    addresses: [],
    custom_fields: {},
    is_favorite: false,
    created_at: '2026-01-01T00:00:00Z',
    updated_at: '2026-01-01T00:00:00Z',
    ...overrides,
  };
}

describe('PersonList', () => {
  it('renders labeled phone number values, not [object Object]', () => {
    const person = makePerson({
      phone_numbers: [
        { label: 'mobile', value: '(612) 805-3044' },
        { label: 'home', value: '(555) 000-1111' },
      ],
    });

    render(<PersonList persons={[person]} onEdit={vi.fn()} onDelete={vi.fn()} />);

    expect(screen.getByText('(612) 805-3044 · (555) 000-1111')).toBeInTheDocument();
    expect(screen.queryByText(/object Object/)).not.toBeInTheDocument();
  });

  it('toggles favorite state via the star button', async () => {
    const onToggleFavorite = vi.fn();
    const person = makePerson({ is_favorite: false });

    render(
      <PersonList
        persons={[person]}
        onEdit={vi.fn()}
        onDelete={vi.fn()}
        onToggleFavorite={onToggleFavorite}
      />,
    );

    const star = screen.getByRole('button', { name: /favorite ada lovelace/i });
    expect(star).toHaveAttribute('aria-pressed', 'false');
    star.click();
    expect(onToggleFavorite).toHaveBeenCalledWith(person);
  });

  it('shows a shared-by badge and hides delete for a non-owned contact', () => {
    const person = makePerson({ is_owner: false, owner_display_name: 'Alice' });

    render(<PersonList persons={[person]} onEdit={vi.fn()} onDelete={vi.fn()} />);

    expect(screen.getByText(/shared by alice/i)).toBeInTheDocument();
    expect(screen.queryByRole('button', { name: /^delete$/i })).not.toBeInTheDocument();
  });

  it('shows the delete button for an owned contact', () => {
    const person = makePerson({ is_owner: true });

    render(<PersonList persons={[person]} onEdit={vi.fn()} onDelete={vi.fn()} />);

    expect(screen.queryByText(/shared by/i)).not.toBeInTheDocument();
    expect(screen.getByRole('button', { name: /^delete$/i })).toBeInTheDocument();
  });

  it('hides Google name presentation metadata from custom fields while rendering the API display name', () => {
    const person = makePerson({
      display_name: 'Ada Lovelace',
      display_name_override: 'Augusta Byron',
      custom_fields: {
        contacts_pronouns: 'they/them',
        contacts_name_presentation: 'first chunk',
        contacts_name_presentation_1: 'second chunk',
        contacts_name_presentation_2: 'third chunk',
        '  contacts_name_presentation_3': 'fourth chunk',
        favorite_color: 'blue',
      },
    });

    render(<PersonList persons={[person]} onEdit={vi.fn()} onDelete={vi.fn()} />);

    expect(screen.getByText('Ada Lovelace')).toBeInTheDocument();
    expect(screen.getByText('favorite_color: blue')).toBeInTheDocument();
    expect(screen.queryByText(/contacts_pronouns/)).not.toBeInTheDocument();
    expect(screen.queryByText(/contacts_name_presentation/)).not.toBeInTheDocument();
    expect(screen.queryByText('Augusta Byron')).not.toBeInTheDocument();
  });
});
