import { describe, expect, it } from 'vitest';
import {
  buildCustomFields,
  coerceValue,
  inferType,
  validateKey,
  validateValue,
} from '../src/customFields';

describe('validateKey', () => {
  it('accepts freeform keys', () => {
    expect(validateKey('blood_type')).toBeNull();
    expect(validateKey('age')).toBeNull();
    expect(validateKey('Blood Type')).toBeNull();
    expect(validateKey('BloodType')).toBeNull();
    expect(validateKey('blood-type')).toBeNull();
    expect(validateKey('T-Shirt Size')).toBeNull();
    expect(validateKey('Employee ID #')).toBeNull();
  });

  it('rejects invalid keys', () => {
    expect(validateKey('')).not.toBeNull();
    expect(validateKey('   ')).not.toBeNull();
    expect(validateKey('contacts_pronouns')).not.toBeNull();
    expect(validateKey('Pronouns')).not.toBeNull();
    expect(validateKey(' Pronouns ')).not.toBeNull();
    expect(validateKey('contacts_local_id')).not.toBeNull();
    expect(validateKey('contacts_sync_metadata')).not.toBeNull();
    expect(validateKey('contacts_name_presentation')).not.toBeNull();
    expect(validateKey('contacts_name_presentation_1')).not.toBeNull();
    expect(validateKey('contacts_name_presentation_23')).not.toBeNull();
    expect(validateKey('  contacts_name_presentation_24')).not.toBeNull();
    expect(validateKey('real_FirstName')).not.toBeNull();
    expect(validateKey(' real_CustomField ')).not.toBeNull();
    expect(validateKey('has\ttab')).not.toBeNull();
    expect(validateKey('a'.repeat(65))).not.toBeNull();
  });
});

describe('validateValue', () => {
  it('validates numbers', () => {
    expect(validateValue('number', '42')).toBeNull();
    expect(validateValue('number', 'abc')).not.toBeNull();
  });

  it('validates booleans', () => {
    expect(validateValue('boolean', 'true')).toBeNull();
    expect(validateValue('boolean', 'maybe')).not.toBeNull();
  });

  it('validates dates', () => {
    expect(validateValue('date', '2026-08-25')).toBeNull();
    expect(validateValue('date', 'not-a-date')).not.toBeNull();
  });
});

describe('coerceValue', () => {
  it('coerces to typed values', () => {
    expect(coerceValue('number', '42')).toBe(42);
    expect(coerceValue('boolean', 'true')).toBe(true);
    expect(coerceValue('string', 'hi')).toBe('hi');
  });
});

describe('inferType', () => {
  it('infers types from values', () => {
    expect(inferType(42)).toBe('number');
    expect(inferType(true)).toBe('boolean');
    expect(inferType('2026-08-25')).toBe('date');
    expect(inferType('hello')).toBe('string');
  });
});

describe('buildCustomFields', () => {
  it('builds a payload and reports errors', () => {
    const { fields, errors } = buildCustomFields([
      { key: 'blood_type', type: 'string', value: 'O+' },
      { key: 'age', type: 'number', value: '30' },
      { key: '   ', type: 'string', value: 'x' },
    ]);
    expect(fields).toEqual({ blood_type: 'O+', age: 30 });
    expect(errors[2]).toBeDefined();
  });

  it('flags duplicate keys', () => {
    const { errors } = buildCustomFields([
      { key: 'dup', type: 'string', value: 'a' },
      { key: 'dup', type: 'string', value: 'b' },
    ]);
    expect(errors[1]).toBe('Duplicate key');
  });
});
