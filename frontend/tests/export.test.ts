import { afterEach, describe, expect, it, vi } from 'vitest';
import { exportContacts } from '../src/api';

describe('contact export API', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('requests the CSV with credentials', async () => {
    const fetch = vi
      .fn()
      .mockResolvedValue(
        new Response('hello', {
          status: 200,
          headers: { 'Content-Type': 'text/csv; charset=utf-8' },
        }),
      );
    vi.stubGlobal('fetch', fetch);
    expect((await exportContacts()).type).toBe('text/csv;charset=utf-8');
    expect(fetch).toHaveBeenCalledWith('/api/v1/persons/export.csv', {
      credentials: 'include',
      headers: { Accept: 'text/csv' },
    });
  });

  it('rejects API failures and unexpected login pages', async () => {
    const fetch = vi
      .fn()
      .mockResolvedValueOnce(
        new Response(JSON.stringify({ error: { message: 'Export failed' } }), { status: 500 }),
      )
      .mockResolvedValueOnce(
        new Response('<html>login</html>', {
          status: 200,
          headers: { 'Content-Type': 'text/html' },
        }),
      );
    vi.stubGlobal('fetch', fetch);
    await expect(exportContacts()).rejects.toThrow('Export failed');
    await expect(exportContacts()).rejects.toThrow('did not return a CSV');
  });
});
