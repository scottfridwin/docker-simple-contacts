const RESERVED_SYNC_FIELDS = new Set([
  'google_resource_name',
  '_google_updated_at',
  'contacts_local_id',
  'contacts_sync_metadata',
  'contacts_pronouns',
  'Pronouns',
]);

export const GOOGLE_NAME_PRESENTATION_PREFIX = 'contacts_name_presentation';
export const GOOGLE_READABLE_NAME_FIELDS_PREFIX = 'real_';

export function isGoogleNamePresentationField(key: string): boolean {
  const normalizedKey = key.trim();
  return (
    normalizedKey.startsWith(GOOGLE_NAME_PRESENTATION_PREFIX) ||
    normalizedKey.startsWith(GOOGLE_READABLE_NAME_FIELDS_PREFIX)
  );
}

export function isReservedSyncField(key: string): boolean {
  return RESERVED_SYNC_FIELDS.has(key.trim()) || isGoogleNamePresentationField(key);
}
