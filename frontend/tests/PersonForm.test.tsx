import { describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { PersonForm } from '../src/components/PersonForm';
import type { Person } from '../src/types';

function makePerson(overrides: Partial<Person> = {}): Person {
  return {
    id: 'p1',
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

describe('PersonForm', () => {
  it('requires a first name or company name', async () => {
    const onSubmit = vi.fn();
    render(<PersonForm onSubmit={onSubmit} onCancel={() => {}} />);

    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    expect(onSubmit).not.toHaveBeenCalled();
    expect(screen.getByText(/first name or company name is required/i)).toBeInTheDocument();
    expect(screen.queryByText(/last name is required/i)).not.toBeInTheDocument();
  });

  it('submits a business without a personal name', async () => {
    const onSubmit = vi.fn();
    render(<PersonForm onSubmit={onSubmit} onCancel={() => {}} />);
    await userEvent.type(screen.getByLabelText('Company'), "Bob's Plumbing");
    await userEvent.click(screen.getByRole('button', { name: /save/i }));
    expect(onSubmit).toHaveBeenCalledWith(
      expect.objectContaining({
        first_name: '',
        last_name: '',
        organization: { name: "Bob's Plumbing", title: '', department: '' },
      }),
    );
  });

  it('allows a missing last name and uses the suffix as context', async () => {
    const onSubmit = vi.fn();
    render(<PersonForm onSubmit={onSubmit} onCancel={() => {}} />);

    await userEvent.type(screen.getByLabelText(/first name/i), 'Bob');
    await userEvent.type(screen.getByLabelText(/suffix/i), 'Neighbor');
    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    expect(onSubmit).toHaveBeenCalledWith(
      expect.objectContaining({ first_name: 'Bob', last_name: '', suffix: 'Neighbor' }),
    );
  });

  it('submits valid values including custom fields', async () => {
    const onSubmit = vi.fn();
    render(<PersonForm onSubmit={onSubmit} onCancel={() => {}} />);

    await userEvent.type(screen.getByLabelText(/first name/i), 'Scott');
    await userEvent.type(screen.getByLabelText(/last name/i), 'Fridlund');
    await userEvent.type(screen.getByLabelText(/suffix/i), 'Jr.');
    await userEvent.type(screen.getByLabelText('Display Name'), 'Scotty Fridlund');
    await userEvent.type(screen.getByLabelText('Annotation'), 'Neighbor');

    await userEvent.click(screen.getByRole('button', { name: /add middle names/i }));
    await userEvent.type(screen.getByLabelText('Middle names 1'), 'A');
    await userEvent.click(screen.getByRole('button', { name: /add middle names/i }));
    await userEvent.type(screen.getByLabelText('Middle names 2'), 'B');

    await userEvent.click(screen.getByRole('button', { name: /add custom field/i }));
    await userEvent.type(screen.getByLabelText('custom field key 0'), 'blood_type');
    await userEvent.type(screen.getByLabelText('custom field value 0'), 'O+');

    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    expect(onSubmit).toHaveBeenCalledTimes(1);
    expect(onSubmit).toHaveBeenCalledWith({
      first_name: 'Scott',
      last_name: 'Fridlund',
      suffix: 'Jr.',
      display_name_override: 'Scotty Fridlund',
      annotation: 'Neighbor',
      nickname: '',
      pronouns: '',
      birthdate: '',
      emails: [],
      phone_numbers: [],
      addresses: [],
      organization: { name: '', title: '', department: '' },
      notes: '',
      middle_names: ['A', 'B'],
      custom_fields: { blood_type: 'O+' },
      labels: [],
      sync_metadata: {},
    });
  });

  it('initializes presentation fields and preserves reserved Google metadata without exposing it', async () => {
    const onSubmit = vi.fn();
    const person = makePerson({
      display_name_override: '  Scotty  ',
      annotation: ' Neighbor ',
      custom_fields: {
        contacts_pronouns: 'they/them',
        contacts_name_presentation: 'first chunk',
        contacts_name_presentation_1: 'second chunk',
        contacts_name_presentation_2: 'third chunk',
        '  contacts_name_presentation_3': 'fourth chunk',
        Pronouns: 'they/them',
        real_FirstName: 'Scotty',
        real_CustomField: 'preserved',
      },
    });

    render(<PersonForm initial={person} onSubmit={onSubmit} onCancel={() => {}} />);

    expect(screen.getByLabelText('Display Name')).toHaveValue('  Scotty  ');
    expect(screen.getByLabelText('Annotation')).toHaveValue(' Neighbor ');
    expect(screen.queryByLabelText('custom field key 0')).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    expect(onSubmit).toHaveBeenCalledWith(
      expect.objectContaining({
        display_name_override: '  Scotty  ',
        annotation: ' Neighbor ',
        custom_fields: {
          contacts_pronouns: 'they/them',
          contacts_name_presentation: 'first chunk',
          contacts_name_presentation_1: 'second chunk',
          contacts_name_presentation_2: 'third chunk',
          '  contacts_name_presentation_3': 'fourth chunk',
          Pronouns: 'they/them',
          real_FirstName: 'Scotty',
          real_CustomField: 'preserved',
        },
      }),
    );
  });

  it('shows server validation errors beside Display Name and Annotation', () => {
    render(
      <PersonForm
        serverErrors={{
          display_name_override: 'Display Name is too long',
          annotation: 'Annotation is too long',
        }}
        onSubmit={vi.fn()}
        onCancel={() => {}}
      />,
    );

    expect(screen.getByLabelText('Display Name').closest('.field')).toHaveTextContent(
      'Display Name is too long',
    );
    expect(screen.getByLabelText('Annotation').closest('.field')).toHaveTextContent(
      'Annotation is too long',
    );
  });

  it('blocks submit on invalid custom field key', async () => {
    const onSubmit = vi.fn();
    render(<PersonForm onSubmit={onSubmit} onCancel={() => {}} />);

    await userEvent.type(screen.getByLabelText(/first name/i), 'A');
    await userEvent.type(screen.getByLabelText(/last name/i), 'B');
    await userEvent.click(screen.getByRole('button', { name: /add custom field/i }));
    await userEvent.type(screen.getByLabelText('custom field key 0'), '   ');
    await userEvent.type(screen.getByLabelText('custom field value 0'), 'x');
    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    expect(onSubmit).not.toHaveBeenCalled();
    expect(screen.getByText(/key is required/i)).toBeInTheDocument();
  });

  it('submits labeled emails, phone numbers, addresses, organization, and notes', async () => {
    const onSubmit = vi.fn();
    render(<PersonForm onSubmit={onSubmit} onCancel={() => {}} />);

    await userEvent.type(screen.getByLabelText(/first name/i), 'Scott');
    await userEvent.type(screen.getByLabelText(/last name/i), 'Fridlund');

    await userEvent.click(screen.getByRole('button', { name: /add emails/i }));
    await userEvent.type(screen.getByLabelText('Emails 1 label'), 'work');
    await userEvent.type(screen.getByLabelText('Emails 1'), 'scott@example.com');

    await userEvent.click(screen.getByRole('button', { name: /add phone numbers/i }));
    await userEvent.type(screen.getByLabelText('Phone numbers 1 label'), 'mobile');
    await userEvent.type(screen.getByLabelText('Phone numbers 1'), '+1-555-0100');

    await userEvent.click(screen.getByRole('button', { name: /add address/i }));
    await userEvent.type(screen.getByLabelText('address 1 city'), 'Springfield');

    await userEvent.type(screen.getByLabelText(/company/i), 'Acme');
    await userEvent.type(screen.getByLabelText(/^title$/i), 'Engineer');
    await userEvent.type(screen.getByLabelText(/notes/i), 'Met at a conference.');

    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    expect(onSubmit).toHaveBeenCalledTimes(1);
    const submitted = onSubmit.mock.calls[0][0];
    expect(submitted.emails).toEqual([{ label: 'work', value: 'scott@example.com' }]);
    expect(submitted.phone_numbers).toEqual([{ label: 'mobile', value: '+1-555-0100' }]);
    expect(submitted.addresses).toEqual([
      { label: '', street: '', city: 'Springfield', region: '', postal_code: '', country: '' },
    ]);
    expect(submitted.organization).toEqual({ name: 'Acme', title: 'Engineer', department: '' });
    expect(submitted.notes).toBe('Met at a conference.');
  });

  it('shows relationships but not share management for a non-owned contact', async () => {
    const onLeaveShare = vi.fn();
    const person = makePerson({ is_owner: false, owner_display_name: 'Alice' });

    render(
      <PersonForm
        initial={person}
        onSubmit={vi.fn()}
        onCancel={() => {}}
        onLeaveShare={onLeaveShare}
      />,
    );

    expect(screen.getByText(/shared by alice/i)).toBeInTheDocument();
    expect(screen.getByRole('group', { name: /relationships/i })).toBeInTheDocument();
    expect(screen.queryByRole('group', { name: /sharing/i })).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole('button', { name: /remove from my contacts/i }));
    expect(onLeaveShare).toHaveBeenCalledWith(person);
  });
});
