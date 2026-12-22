import { describe, expect, it, vi, beforeEach } from 'vitest';
import { act, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import App from '../src/App';
import type { PersonListResponse, SyncAccountListResponse } from '../src/types';

const mocks = vi.hoisted(() => ({
  listPersons: vi.fn(),
  listDeletedPersons: vi.fn(),
  listSyncAccounts: vi.fn(),
  beginGoogleSync: vi.fn(),
  createPerson: vi.fn(),
  deletePerson: vi.fn(),
  permanentlyDeletePerson: vi.fn(),
  restorePerson: vi.fn(),
  updatePerson: vi.fn(),
  updateSyncAccount: vi.fn(),
  deleteSyncAccount: vi.fn(),
  exportContacts: vi.fn(),
  listRelationships: vi.fn(),
  listShares: vi.fn(),
}));

vi.mock('../src/api', async () => {
  const actual = await vi.importActual<typeof import('../src/api')>('../src/api');
  return {
    ...actual,
    listPersons: mocks.listPersons,
    listDeletedPersons: mocks.listDeletedPersons,
    listSyncAccounts: mocks.listSyncAccounts,
    beginGoogleSync: mocks.beginGoogleSync,
    createPerson: mocks.createPerson,
    deletePerson: mocks.deletePerson,
    permanentlyDeletePerson: mocks.permanentlyDeletePerson,
    restorePerson: mocks.restorePerson,
    updatePerson: mocks.updatePerson,
    updateSyncAccount: mocks.updateSyncAccount,
    deleteSyncAccount: mocks.deleteSyncAccount,
    exportContacts: mocks.exportContacts,
    listRelationships: mocks.listRelationships,
    listShares: mocks.listShares,
  };
});

describe('App sync integration', () => {
  beforeEach(() => {
    vi.resetAllMocks();
    const persons: PersonListResponse = {
      data: [],
      page: 1,
      page_size: 25,
      total: 0,
      total_pages: 0,
    };
    const syncAccounts: SyncAccountListResponse = { data: [] };
    mocks.listPersons.mockResolvedValue(persons);
    mocks.listDeletedPersons.mockResolvedValue(persons);
    mocks.listSyncAccounts.mockResolvedValue(syncAccounts);
    mocks.beginGoogleSync.mockResolvedValue({
      authorization_url: 'https://accounts.google.com/o/oauth2/v2/auth?state=abc',
      state: 'abc',
    });
    mocks.updateSyncAccount.mockResolvedValue({});
    mocks.deleteSyncAccount.mockResolvedValue(undefined);
    mocks.listRelationships.mockResolvedValue({ data: [] });
    mocks.listShares.mockResolvedValue({ data: [] });
    Object.defineProperty(window, 'open', {
      value: vi.fn().mockReturnValue({ close: vi.fn() }),
      writable: true,
    });
    Object.defineProperty(window, 'location', {
      value: { origin: 'https://contacts.example', pathname: '/', assign: vi.fn() },
      writable: true,
    });
  });

  it('renders the privacy policy at /privacy without loading app data', () => {
    Object.defineProperty(window, 'location', {
      value: { origin: 'https://contacts.example', pathname: '/privacy', assign: vi.fn() },
      writable: true,
    });

    render(<App />);

    expect(screen.getByRole('heading', { name: /privacy policy/i })).toBeInTheDocument();
    expect(screen.getByText(/family and direct-relations group/i)).toBeInTheDocument();
    expect(mocks.listPersons).not.toHaveBeenCalled();
    expect(mocks.listSyncAccounts).not.toHaveBeenCalled();
  });

  it('uses one search across contact fields instead of separate name filters', async () => {
    render(<App />);

    await userEvent.type(screen.getByRole('searchbox', { name: 'Search contacts' }), 'tag');

    await waitFor(() => {
      expect(mocks.listPersons.mock.calls.some(([params]) => params?.search === 'tag')).toBe(true);
    });
    expect(screen.queryByLabelText('filter first name')).not.toBeInTheDocument();
    expect(screen.queryByLabelText('filter last name')).not.toBeInTheDocument();
  });

  it('downloads the full export independently of the current search', async () => {
    const blob = new Blob(['csv'], { type: 'text/csv' });
    mocks.exportContacts.mockResolvedValue(blob);
    const createURL = vi.fn().mockReturnValue('blob:contacts');
    const revokeURL = vi.fn();
    Object.defineProperty(URL, 'createObjectURL', { value: createURL, configurable: true });
    Object.defineProperty(URL, 'revokeObjectURL', { value: revokeURL, configurable: true });
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    render(<App />);
    await userEvent.type(screen.getByRole('searchbox', { name: 'Search contacts' }), 'filtered');
    await userEvent.click(screen.getByRole('button', { name: 'Export CSV' }));
    await waitFor(() => expect(click).toHaveBeenCalledOnce());
    expect(mocks.exportContacts).toHaveBeenCalledWith();
    expect(createURL).toHaveBeenCalledWith(blob);
    click.mockRestore();
  });

  it('reports an export failure and lets the user retry', async () => {
    mocks.exportContacts.mockRejectedValueOnce(new Error('Export unavailable'));
    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: 'Export CSV' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('Export unavailable');
    mocks.exportContacts.mockResolvedValue(new Blob(['csv']));
    const click = vi.spyOn(HTMLAnchorElement.prototype, 'click').mockImplementation(() => {});
    await userEvent.click(screen.getByRole('button', { name: 'Retry export' }));
    await waitFor(() => expect(mocks.exportContacts).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.queryByText('Export unavailable')).not.toBeInTheDocument());
    click.mockRestore();
  });

  it('shows public app purpose content when authentication is required', async () => {
    const { ApiRequestError } = await import('../src/api');
    mocks.listPersons.mockRejectedValueOnce(
      new ApiRequestError(401, 'unauthorized', 'Unauthorized'),
    );

    render(<App />);

    expect(
      await screen.findByRole('heading', {
        name: /family contact manager with optional google sync/i,
      }),
    ).toBeInTheDocument();
    expect(screen.getByText(/review this page without signing in/i)).toBeInTheDocument();
    expect(screen.getByRole('link', { name: /privacy policy/i })).toHaveAttribute(
      'href',
      '/privacy',
    );
  });

  it('renders sync panel and configured accounts', async () => {
    mocks.listSyncAccounts.mockResolvedValueOnce({
      data: [
        {
          id: '1',
          owner_id: null,
          provider: 'google',
          provider_account_id: 'people/abc',
          access_token: null,
          refresh_token: null,
          expires_at: null,
          scope: 'contacts',
          sync_cursor: 'cursor-1',
          sync_frequency_minutes: 30,
          status: 'connected',
          last_synced_at: '2026-09-08T12:00:00Z',
          last_error: null,
          created_at: '2026-09-08T11:00:00Z',
          updated_at: '2026-09-08T12:00:00Z',
        },
      ],
    });

    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    expect(await screen.findByRole('heading', { name: /connected accounts/i })).toBeInTheDocument();
    expect(screen.getByText('google')).toBeInTheDocument();
    expect(screen.getByRole('spinbutton', { name: /sync frequency minutes/i })).toHaveValue(30);
    expect(screen.getByRole('button', { name: /add google account/i })).toBeInTheDocument();
  });

  it('starts the google connect flow from the ui', async () => {
    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    await userEvent.click(screen.getByRole('button', { name: /connect google/i }));

    await waitFor(() => {
      expect(mocks.beginGoogleSync).toHaveBeenCalledWith();
    });
    expect(window.open).toHaveBeenCalledWith(
      'https://accounts.google.com/o/oauth2/v2/auth?state=abc',
      'google-sync',
      'popup,width=520,height=760',
    );
    expect(window.location.assign).not.toHaveBeenCalled();
  });

  it('falls back to same-tab navigation when popup is blocked', async () => {
    (window.open as unknown as ReturnType<typeof vi.fn>).mockReturnValueOnce(null);
    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    await userEvent.click(screen.getByRole('button', { name: /connect google/i }));

    await waitFor(() => {
      expect(window.location.assign).toHaveBeenCalledWith(
        'https://accounts.google.com/o/oauth2/v2/auth?state=abc',
      );
    });
  });

  it('opens and closes the sync drawer', async () => {
    render(<App />);

    expect(screen.queryByRole('heading', { name: /connected accounts/i })).not.toBeInTheDocument();

    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));
    expect(await screen.findByRole('heading', { name: /connected accounts/i })).toBeInTheDocument();

    await userEvent.click(screen.getByRole('button', { name: /close sync settings/i }));
    await waitFor(() => {
      expect(
        screen.queryByRole('heading', { name: /connected accounts/i }),
      ).not.toBeInTheDocument();
    });
  });

  // Guards a real production bug: removing a contact's last label (or last
  // email/phone/address) silently never saved, because the payload sent
  // `undefined` instead of an empty array for an emptied field - the backend
  // treats an absent key as "no change", not "clear this field".
  it('saves removing the last label as an empty array instead of omitting the field', async () => {
    const person = {
      id: 'p1',
      first_name: 'Scott',
      middle_names: [],
      last_name: 'Fridlund',
      display_name: 'Scott Fridlund',
      emails: [],
      phone_numbers: [],
      addresses: [],
      custom_fields: {},
      labels: ['Test Label 1'],
      is_favorite: false,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
    };
    mocks.listPersons.mockImplementation((params?: { favorite?: boolean }) =>
      Promise.resolve(
        params?.favorite
          ? { data: [], page: 1, page_size: 25, total: 0, total_pages: 0 }
          : { data: [person], page: 1, page_size: 25, total: 1, total_pages: 1 },
      ),
    );
    mocks.updatePerson.mockResolvedValue({ ...person, labels: [] });

    render(<App />);

    await userEvent.click(await screen.findByRole('button', { name: /edit/i }));
    await userEvent.click(screen.getByRole('button', { name: /remove labels 1/i }));
    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    await waitFor(() => expect(mocks.updatePerson).toHaveBeenCalledTimes(1));
    const [, payload] = mocks.updatePerson.mock.calls[0];
    expect(payload.labels).toEqual([]);
    expect(payload.updated_at).toBe('2026-01-01T00:00:00Z');
  });

  it('creates a contact with the entered suffix, display name, and annotation', async () => {
    render(<App />);

    await userEvent.click(await screen.findByRole('button', { name: /add contact/i }));
    await userEvent.type(screen.getByLabelText('First name'), 'Ada');
    await userEvent.type(screen.getByLabelText('Last name'), 'Lovelace');
    await userEvent.type(screen.getByLabelText('Suffix'), 'Jr.');
    await userEvent.type(screen.getByLabelText('Display Name'), ' Augusta Byron ');
    await userEvent.type(screen.getByLabelText('Annotation'), ' Mathematician ');
    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    await waitFor(() => expect(mocks.createPerson).toHaveBeenCalledTimes(1));
    expect(mocks.createPerson.mock.calls[0][0]).toEqual(
      expect.objectContaining({
        suffix: 'Jr.',
        display_name_override: ' Augusta Byron ',
        annotation: ' Mathematician ',
      }),
    );
    const sent = JSON.parse(JSON.stringify(mocks.createPerson.mock.calls[0][0]));
    for (const field of ['nickname', 'pronouns', 'birthdate', 'notes']) {
      expect(sent).not.toHaveProperty(field);
    }
  });

  it('clears suffix, display name, and annotation when their edit fields are emptied', async () => {
    const person = {
      id: 'p1',
      first_name: 'Ada',
      middle_names: [],
      last_name: 'Lovelace',
      suffix: 'Jr.',
      display_name_override: 'Augusta Byron',
      annotation: 'Mathematician',
      display_name: 'Ada Lovelace',
      emails: [],
      phone_numbers: [],
      addresses: [],
      custom_fields: {
        contacts_pronouns: 'they/them',
        contacts_name_presentation: 'first chunk',
        contacts_name_presentation_1: 'second chunk',
      },
      labels: [],
      is_favorite: false,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
    };
    mocks.listPersons.mockImplementation((params?: { favorite?: boolean }) =>
      Promise.resolve(
        params?.favorite
          ? { data: [], page: 1, page_size: 25, total: 0, total_pages: 0 }
          : { data: [person], page: 1, page_size: 25, total: 1, total_pages: 1 },
      ),
    );
    mocks.updatePerson.mockResolvedValue(person);

    render(<App />);

    await userEvent.click(await screen.findByRole('button', { name: /edit/i }));
    await userEvent.clear(screen.getByLabelText('Suffix'));
    await userEvent.clear(screen.getByLabelText('Display Name'));
    await userEvent.clear(screen.getByLabelText('Annotation'));
    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    await waitFor(() => expect(mocks.updatePerson).toHaveBeenCalledTimes(1));
    expect(mocks.updatePerson.mock.calls[0][1]).toEqual(
      expect.objectContaining({
        suffix: null,
        display_name_override: null,
        annotation: null,
        custom_fields: {
          contacts_pronouns: 'they/them',
          contacts_name_presentation: 'first chunk',
          contacts_name_presentation_1: 'second chunk',
        },
      }),
    );
  });

  it.each([
    {
      label: 'clears',
      clear: true,
      expected: { nickname: null, pronouns: null, birthdate: null, notes: null },
    },
    {
      label: 'preserves',
      clear: false,
      expected: {
        nickname: 'Countess',
        pronouns: 'she/her',
        birthdate: '1815-12-10',
        notes: 'Mathematician',
      },
    },
  ])('$label optional fields on edit', async ({ clear, expected }) => {
    const person = {
      id: 'p1',
      first_name: 'Ada',
      middle_names: [],
      last_name: 'Lovelace',
      display_name: 'Countess Lovelace',
      nickname: 'Countess',
      pronouns: 'she/her',
      birthdate: '1815-12-10',
      notes: 'Mathematician',
      emails: [],
      phone_numbers: [],
      addresses: [],
      custom_fields: {},
      labels: [],
      is_favorite: false,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
    };
    mocks.listPersons.mockImplementation((params?: { favorite?: boolean }) =>
      Promise.resolve(
        params?.favorite
          ? { data: [], page: 1, page_size: 25, total: 0, total_pages: 0 }
          : { data: [person], page: 1, page_size: 25, total: 1, total_pages: 1 },
      ),
    );
    mocks.updatePerson.mockResolvedValue(person);

    render(<App />);
    await userEvent.click(await screen.findByRole('button', { name: /edit/i }));
    if (clear) {
      for (const label of ['Nickname', 'Pronouns', 'Birthdate', 'Notes']) {
        await userEvent.clear(screen.getByLabelText(label));
      }
    }
    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    await waitFor(() => expect(mocks.updatePerson).toHaveBeenCalledTimes(1));
    expect(mocks.updatePerson.mock.calls[0][1]).toEqual(
      expect.objectContaining({
        ...expected,
        updated_at: person.updated_at,
      }),
    );
  });

  it('clears an organization when converting a business to a person', async () => {
    const person = {
      id: 'business1',
      first_name: '',
      middle_names: [],
      last_name: '',
      display_name: "Bob's Plumbing",
      organization: { name: "Bob's Plumbing", title: '', department: '' },
      emails: [],
      phone_numbers: [],
      addresses: [],
      custom_fields: {},
      labels: [],
      is_favorite: false,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
    };
    mocks.listPersons.mockImplementation((params?: { favorite?: boolean }) =>
      Promise.resolve(
        params?.favorite
          ? { data: [], page: 1, page_size: 25, total: 0, total_pages: 0 }
          : { data: [person], page: 1, page_size: 25, total: 1, total_pages: 1 },
      ),
    );
    mocks.updatePerson.mockResolvedValue(person);
    render(<App />);
    await userEvent.click(await screen.findByRole('button', { name: /edit/i }));
    await userEvent.type(screen.getByLabelText(/first name/i), 'Bob');
    await userEvent.clear(screen.getByLabelText('Company'));
    await userEvent.click(screen.getByRole('button', { name: /save/i }));
    await waitFor(() => expect(mocks.updatePerson).toHaveBeenCalledTimes(1));
    expect(mocks.updatePerson.mock.calls[0][1]).toEqual(
      expect.objectContaining({ first_name: 'Bob', organization: null }),
    );
  });

  it('reloads the latest person and keeps edit mode after a save conflict', async () => {
    const stalePerson = {
      id: 'p1',
      first_name: 'Ada',
      middle_names: [],
      last_name: 'Lovelace',
      display_name: 'Ada Lovelace',
      emails: [],
      phone_numbers: [],
      addresses: [],
      custom_fields: {},
      labels: [],
      is_favorite: false,
      created_at: '2026-01-01T00:00:00Z',
      updated_at: '2026-01-01T00:00:00Z',
    };
    const latestPerson = {
      ...stalePerson,
      first_name: 'Augusta',
      display_name: 'Augusta Lovelace',
      updated_at: '2026-01-01T00:01:00Z',
    };
    mocks.listPersons.mockImplementation((params?: { favorite?: boolean }) =>
      Promise.resolve(
        params?.favorite
          ? { data: [], page: 1, page_size: 25, total: 0, total_pages: 0 }
          : { data: [stalePerson], page: 1, page_size: 25, total: 1, total_pages: 1 },
      ),
    );
    mocks.updatePerson.mockImplementation(async () => {
      const { ApiRequestError } = await import('../src/api');
      throw new ApiRequestError(
        409,
        'conflict',
        'person changed since it was loaded',
        undefined,
        latestPerson,
      );
    });

    render(<App />);

    await userEvent.click(await screen.findByRole('button', { name: /edit/i }));
    await userEvent.clear(screen.getByLabelText(/last name/i));
    await userEvent.type(screen.getByLabelText(/last name/i), 'Byron');
    await userEvent.click(screen.getByRole('button', { name: /save/i }));

    expect(await screen.findByText(/latest version is loaded/i)).toBeInTheDocument();
    expect(await screen.findByDisplayValue('Augusta')).toBeInTheDocument();
  });

  it('enables save only after account changes and submits updated values', async () => {
    mocks.listSyncAccounts.mockResolvedValueOnce({
      data: [
        {
          id: '1',
          owner_id: null,
          provider: 'google',
          provider_account_id: 'people/abc',
          access_token: null,
          refresh_token: null,
          expires_at: null,
          scope: 'contacts',
          sync_cursor: 'cursor-1',
          sync_frequency_minutes: 30,
          status: 'connected',
          last_synced_at: '2026-09-08T12:00:00Z',
          last_error: null,
          created_at: '2026-09-08T11:00:00Z',
          updated_at: '2026-09-08T12:00:00Z',
        },
      ],
    });

    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    const saveButton = await screen.findByRole('button', { name: /save changes/i });
    expect(saveButton).toBeDisabled();

    await userEvent.clear(screen.getByRole('spinbutton', { name: /sync frequency minutes/i }));
    await userEvent.type(screen.getByRole('spinbutton', { name: /sync frequency minutes/i }), '45');

    expect(saveButton).toBeEnabled();
    await userEvent.click(saveButton);

    await waitFor(() => {
      expect(mocks.updateSyncAccount).toHaveBeenCalledWith('1', {
        sync_frequency_minutes: 45,
      });
    });
  });

  it('refreshes the contacts list automatically when the google popup completes, without a manual reload', async () => {
    render(<App />);

    await waitFor(() => {
      // Initial mount fetches both the main list and the favorites section.
      expect(mocks.listPersons).toHaveBeenCalledTimes(2);
    });

    act(() => {
      window.dispatchEvent(
        new MessageEvent('message', {
          origin: 'https://contacts.example',
          data: { type: 'google-sync-complete' },
        }),
      );
    });

    await waitFor(() => {
      expect(mocks.listPersons).toHaveBeenCalledTimes(3);
    });
  });

  it('shows a live syncing indicator before the first background sync completes', async () => {
    mocks.listSyncAccounts.mockResolvedValueOnce({
      data: [
        {
          id: '1',
          owner_id: null,
          provider: 'google',
          provider_account_id: 'people/abc',
          access_token: null,
          refresh_token: null,
          expires_at: null,
          scope: 'contacts',
          sync_cursor: '',
          sync_frequency_minutes: 5,
          status: 'connected',
          last_synced_at: null,
          last_error: null,
          created_at: '2026-09-08T11:00:00Z',
          updated_at: '2026-09-08T11:00:00Z',
        },
      ],
    });

    render(<App />);
    expect(
      await screen.findByRole('button', { name: /open sync settings \(syncing\)/i }),
    ).toBeInTheDocument();

    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    expect(await screen.findByText(/syncing/i)).toBeInTheDocument();
  });

  it('shows the connected account email and supports adding another account', async () => {
    mocks.listSyncAccounts.mockResolvedValueOnce({
      data: [
        {
          id: '1',
          owner_id: null,
          provider: 'google',
          provider_account_id: 'sub-alice',
          display_name: 'alice@example.com',
          expires_at: null,
          scope: 'contacts',
          sync_cursor: 'cursor-1',
          sync_frequency_minutes: 30,
          status: 'connected',
          last_synced_at: '2026-09-08T12:00:00Z',
          last_error: null,
          created_at: '2026-09-08T11:00:00Z',
          updated_at: '2026-09-08T12:00:00Z',
        },
      ],
    });

    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    expect(await screen.findByText('alice@example.com')).toBeInTheDocument();
    expect(screen.getByRole('button', { name: /add google account/i })).toBeInTheDocument();
  });

  it('disconnects an account after confirmation', async () => {
    mocks.listSyncAccounts.mockResolvedValueOnce({
      data: [
        {
          id: '1',
          owner_id: null,
          provider: 'google',
          provider_account_id: 'sub-alice',
          display_name: 'alice@example.com',
          expires_at: null,
          scope: 'contacts',
          sync_cursor: 'cursor-1',
          sync_frequency_minutes: 30,
          status: 'connected',
          last_synced_at: '2026-09-08T12:00:00Z',
          last_error: null,
          created_at: '2026-09-08T11:00:00Z',
          updated_at: '2026-09-08T12:00:00Z',
        },
      ],
    });
    vi.spyOn(window, 'confirm').mockReturnValue(true);

    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    await userEvent.click(await screen.findByRole('button', { name: /disconnect/i }));

    await waitFor(() => {
      expect(mocks.deleteSyncAccount).toHaveBeenCalledWith('1');
    });
  });

  it('shows a reconnect action when an account needs attention', async () => {
    mocks.listSyncAccounts.mockResolvedValueOnce({
      data: [
        {
          id: '1',
          owner_id: null,
          provider: 'google',
          provider_account_id: 'sub-alice',
          display_name: 'alice@example.com',
          expires_at: null,
          scope: 'contacts',
          sync_cursor: 'cursor-1',
          sync_frequency_minutes: 30,
          status: 'reconnect_required',
          last_synced_at: '2026-09-08T12:00:00Z',
          last_error: 'token expired',
          created_at: '2026-09-08T11:00:00Z',
          updated_at: '2026-09-08T12:00:00Z',
        },
      ],
    });

    render(<App />);
    await userEvent.click(screen.getByRole('button', { name: /open sync settings/i }));

    await userEvent.click(await screen.findByRole('button', { name: /^reconnect$/i }));

    await waitFor(() => {
      expect(mocks.beginGoogleSync).toHaveBeenCalled();
    });
  });
});
