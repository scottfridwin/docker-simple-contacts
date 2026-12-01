import type { Person } from '../types';
import { isReservedSyncField } from '../reservedFields';

interface PersonListProps {
  persons: Person[];
  onEdit: (person: Person) => void;
  onDelete: (person: Person) => void;
  deleted?: boolean;
  onRestore?: (person: Person) => void;
  onPermanentDelete?: (person: Person) => void;
  onToggleFavorite?: (person: Person) => void;
}

export function PersonList({
  persons,
  onEdit,
  onDelete,
  deleted,
  onRestore,
  onPermanentDelete,
  onToggleFavorite,
}: PersonListProps) {
  if (persons.length === 0) {
    return (
      <p className="empty">
        {deleted ? 'The recycle bin is empty.' : 'No contacts yet. Add your first one.'}
      </p>
    );
  }

  return (
    <ul className="person-list">
      {persons.map((person) => (
        <li key={person.id} className="person-item">
          <div className="person-summary">
            <span className="person-name">{person.display_name}</span>
            {person.is_owner === false && (
              <span
                className="shared-badge"
                title={`Shared by ${person.owner_display_name ?? 'another account'}`}
              >
                shared by {person.owner_display_name ?? 'another account'}
              </span>
            )}
            {(person.phone_numbers ?? []).length > 0 && (
              <span className="person-meta">
                {person.phone_numbers.map((p) => p.value).join(' · ')}
              </span>
            )}
            {(person.labels ?? []).length > 0 && (
              <span className="person-meta person-labels">
                {person.labels.map((l) => (
                  <span key={l} className="label-chip">
                    {l}
                  </span>
                ))}
              </span>
            )}
            {Object.entries(person.custom_fields ?? {}).some(
              ([key]) => !isReservedSyncField(key),
            ) && (
              <span className="person-meta">
                {Object.entries(person.custom_fields)
                  .filter(([key]) => !isReservedSyncField(key))
                  .map(([k, v]) => `${k}: ${String(v)}`)
                  .join(' · ')}
              </span>
            )}
          </div>
          <div className="person-actions">
            {deleted ? (
              <>
                <button type="button" onClick={() => onRestore?.(person)}>
                  Restore
                </button>
                <button
                  type="button"
                  className="danger"
                  onClick={() => onPermanentDelete?.(person)}
                >
                  Permanently delete
                </button>
              </>
            ) : (
              <>
                <button
                  type="button"
                  className={`btn-icon btn-star${person.is_favorite ? ' is-favorite' : ''}`}
                  onClick={() => onToggleFavorite?.(person)}
                  aria-label={
                    person.is_favorite
                      ? `unfavorite ${person.display_name}`
                      : `favorite ${person.display_name}`
                  }
                  aria-pressed={person.is_favorite}
                >
                  {person.is_favorite ? '★' : '☆'}
                </button>
                <button type="button" onClick={() => onEdit(person)}>
                  Edit
                </button>
                {person.is_owner !== false && (
                  <button type="button" className="danger" onClick={() => onDelete(person)}>
                    Delete
                  </button>
                )}
              </>
            )}
          </div>
        </li>
      ))}
    </ul>
  );
}
