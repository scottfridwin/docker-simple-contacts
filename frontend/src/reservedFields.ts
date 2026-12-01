const RESERVED_SYNC_FIELDS = new Set([
  'google_resource_name',
  '_google_updated_at',
  'contacts_local_id',
  'contacts_pronouns',
]);

export const GOOGLE_NAME_PRESENTATION_PREFIX = 'contacts_name_presentation';

export function isGoogleNamePresentationField(key: string): boolean {
  return key.trimStart().startsWith(GOOGLE_NAME_PRESENTATION_PREFIX);
}

export function isReservedSyncField(key: string): boolean {
  return RESERVED_SYNC_FIELDS.has(key) || isGoogleNamePresentationField(key);
}
