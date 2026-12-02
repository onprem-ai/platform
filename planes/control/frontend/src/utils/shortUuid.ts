/**
 * The part of a UUID that tells it apart from its neighbours on screen.
 *
 * Which part that is depends on the UUID's version. A version 7 UUID starts with a
 * millisecond timestamp, so ids created around the same time share their first
 * characters and differ at the end, in the random bits: the short form is the tail.
 * Every other version (random v4, a GPU's UUID) differs from the first character on,
 * and the short form is the head, which is also how operators read an id aloud.
 *
 * A prefix in front of the UUID (`GPU-` on an NVIDIA GPU UUID) is dropped from the
 * short form; the complete value, prefix included, is what gets copied. A value that
 * is not a UUID at all is returned whole, since no part of it is known to be the
 * distinguishing one.
 */

const UUID_PATTERN = /([0-9a-f]{8})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{4})-([0-9a-f]{12})$/i

const SHORT_UUID_LENGTH = 8

export function shortUuid(value: string): string {
  const match = UUID_PATTERN.exec(value)
  if (match === null) return value
  const hex = match.slice(1).join('')
  const version = match[3][0]
  return version === '7'
    ? hex.slice(-SHORT_UUID_LENGTH)
    : hex.slice(0, SHORT_UUID_LENGTH)
}
