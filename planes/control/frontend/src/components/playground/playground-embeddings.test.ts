/**
 * The embedding playground's request and ranking: the query goes first, the texts are
 * ranked by cosine similarity (not by a raw dot product), and an answer of the wrong
 * shape is refused with its reason instead of an empty ranking.
 */

import { describe, expect, it } from 'vitest'
import {
  buildEmbeddingsRequestBody,
  cosineSimilarity,
  readEmbeddingsResult,
  splitTexts,
} from '@/components/playground/playground-embeddings'

describe('the embedding playground arithmetic', () => {
  it('sends the query first, then the texts, and asks for dimensions only when picked', () => {
    expect(buildEmbeddingsRequestBody('probe-embed', 'q', ['a', 'b'], null)).toEqual({
      model: 'probe-embed',
      input: ['q', 'a', 'b'],
    })
    expect(buildEmbeddingsRequestBody('probe-embed', 'q', ['a'], 256)).toEqual({
      model: 'probe-embed',
      input: ['q', 'a'],
      dimensions: 256,
    })
  })

  it('takes every non-empty line of the texts field as one text', () => {
    expect(splitTexts(' first \n\n second\n  \n')).toEqual(['first', 'second'])
  })

  it('computes the cosine similarity of vectors that are not unit length', () => {
    expect(cosineSimilarity([3, 0], [5, 0])).toBeCloseTo(1)
    expect(cosineSimilarity([1, 0], [0, 2])).toBeCloseTo(0)
    expect(cosineSimilarity([1, 1], [-2, -2])).toBeCloseTo(-1)
  })

  it('refuses vectors of different lengths and a vector of zeros, naming why', () => {
    expect(() => cosineSimilarity([1, 2], [1])).toThrow('differ in length (2 and 1)')
    expect(() => cosineSimilarity([0, 0], [1, 0])).toThrow('vector of zeros')
  })

  it('ranks the texts by similarity to the query, whatever order the answer lists them in', () => {
    const answer = {
      data: [
        { index: 2, embedding: [0, 1] },
        { index: 0, embedding: [1, 0] },
        { index: 1, embedding: [0.6, 0.8] },
      ],
      usage: { prompt_tokens: 12, total_tokens: 12 },
    }

    const result = readEmbeddingsResult(answer, ['close', 'far'])

    expect(result.dimension).toBe(2)
    expect(result.rankedTexts.map((ranked) => ranked.text)).toEqual(['close', 'far'])
    expect(result.rankedTexts[0].similarity).toBeCloseTo(0.6)
    expect(result.rankedTexts[0].textIndex).toBe(0)
    expect(result.usage).toEqual({ prompt_tokens: 12, total_tokens: 12 })
  })

  it('refuses an answer with fewer embeddings than inputs, naming both counts', () => {
    const answer = { data: [{ index: 0, embedding: [1, 0] }] }

    expect(() => readEmbeddingsResult(answer, ['a', 'b'])).toThrow(
      'The answer holds 1 embeddings, but the request sent 3 inputs',
    )
  })

  it('refuses an answer that is not an embeddings list', () => {
    expect(() => readEmbeddingsResult({ object: 'error' }, ['a'])).toThrow('no "data" list')
    expect(() => readEmbeddingsResult({ data: [{ index: 0 }] }, [])).toThrow(
      'no numeric "index" and "embedding"',
    )
  })
})
