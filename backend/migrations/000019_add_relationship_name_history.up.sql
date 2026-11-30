CREATE TABLE relationship_name_history (
    relationship_id UUID NOT NULL REFERENCES person_relationships(id) ON DELETE CASCADE,
    person_id UUID NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
    name TEXT NOT NULL,
    PRIMARY KEY (relationship_id, person_id, name)
);

CREATE TABLE relationship_name_tombstones (
    person_id UUID NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
    related_person_id UUID NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
    type TEXT NOT NULL,
    name TEXT NOT NULL,
    PRIMARY KEY (person_id, related_person_id, type, name)
);
