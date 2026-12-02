/**
 * The embedding playground's arithmetic: the request it sends and what it shows of the
 * answer.
 *
 * The playground sends one query and a list of texts to `POST /v1/embeddings` in one
 * request (the query first) and ranks the texts by their cosine similarity to the query.
 * Cosine similarity is computed here, not taken as given: an engine that returns
 * unnormalized vectors would make a plain dot product misleading, so both vectors are
 * divided by their length.
 */

export interface EmbeddingsRequestBody {
  model: string
  input: string[]
  /** Asked only when the operator picked a dimension; absent means the model's own. */
  dimensions?: number
}

/** One item of the OpenAI-compatible `/v1/embeddings` answer. */
interface EmbeddingsResponseItem {
  index: number
  embedding: number[]
}

export interface EmbeddingsUsage {
  prompt_tokens: number | null
  total_tokens: number | null
}

export interface EmbeddingsRankedText {
  /** The text's position in the operator's list, from 0. */
  textIndex: number
  text: string
  /** Cosine similarity to the query, from -1 to 1. */
  similarity: number
}

export interface EmbeddingsResult {
  /** The length of the vectors the model returned. */
  dimension: number
  /** The first values of the query's vector, to show what came back. */
  queryVectorHead: number[]
  /** The texts, most similar to the query first. */
  rankedTexts: EmbeddingsRankedText[]
  usage: EmbeddingsUsage | null
}

/** How many leading values of the query vector the result shows. */
export const QUERY_VECTOR_HEAD_LENGTH = 8

/** The non-empty lines of the texts field, each one text to compare with the query. */
export function splitTexts(textsField: string): string[] {
  return textsField
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '')
}

export function buildEmbeddingsRequestBody(
  routingModelId: string,
  query: string,
  texts: string[],
  dimensions: number | null,
): EmbeddingsRequestBody {
  const body: EmbeddingsRequestBody = { model: routingModelId, input: [query, ...texts] }
  if (dimensions !== null) body.dimensions = dimensions
  return body
}

export function cosineSimilarity(left: number[], right: number[]): number {
  if (left.length !== right.length) {
    throw new Error(
      `The vectors differ in length (${left.length} and ${right.length}), so they cannot be compared`,
    )
  }
  let dot = 0
  let leftSquares = 0
  let rightSquares = 0
  for (let position = 0; position < left.length; position += 1) {
    dot += left[position] * right[position]
    leftSquares += left[position] * left[position]
    rightSquares += right[position] * right[position]
  }
  if (leftSquares === 0 || rightSquares === 0) {
    throw new Error('The model returned a vector of zeros, which has no direction to compare')
  }
  return dot / Math.sqrt(leftSquares * rightSquares)
}

function isResponseItem(value: unknown): value is EmbeddingsResponseItem {
  if (typeof value !== 'object' || value === null) return false
  const item = value as Record<string, unknown>
  return (
    typeof item.index === 'number'
    && Array.isArray(item.embedding)
    && item.embedding.every((component) => typeof component === 'number')
  )
}

function readUsage(value: unknown): EmbeddingsUsage | null {
  if (typeof value !== 'object' || value === null) return null
  const usage = value as Record<string, unknown>
  return {
    prompt_tokens: typeof usage.prompt_tokens === 'number' ? usage.prompt_tokens : null,
    total_tokens: typeof usage.total_tokens === 'number' ? usage.total_tokens : null,
  }
}

/**
 * Read the `/v1/embeddings` answer for a request built by buildEmbeddingsRequestBody.
 * Throws with the reason when the answer is not the shape the request asks for, so the
 * panel shows what is wrong instead of an empty ranking.
 */
export function readEmbeddingsResult(responseJson: unknown, texts: string[]): EmbeddingsResult {
  if (typeof responseJson !== 'object' || responseJson === null) {
    throw new Error('The answer is not a JSON object')
  }
  const response = responseJson as Record<string, unknown>
  if (!Array.isArray(response.data)) {
    throw new Error('The answer has no "data" list of embeddings')
  }
  const items = response.data.filter(isResponseItem)
  if (items.length !== response.data.length) {
    throw new Error('An item of the answer\'s "data" list has no numeric "index" and "embedding"')
  }
  const expectedCount = texts.length + 1
  if (items.length !== expectedCount) {
    throw new Error(
      `The answer holds ${items.length} embeddings, but the request sent ${expectedCount} inputs`,
    )
  }
  const vectorsByIndex = new Map(items.map((item) => [item.index, item.embedding]))
  const queryVector = vectorsByIndex.get(0)
  if (queryVector === undefined) {
    throw new Error('The answer has no embedding with index 0, the query')
  }
  const rankedTexts: EmbeddingsRankedText[] = texts.map((text, textIndex) => {
    const textVector = vectorsByIndex.get(textIndex + 1)
    if (textVector === undefined) {
      throw new Error(`The answer has no embedding with index ${textIndex + 1}`)
    }
    return { textIndex, text, similarity: cosineSimilarity(queryVector, textVector) }
  })
  rankedTexts.sort((left, right) => right.similarity - left.similarity)
  return {
    dimension: queryVector.length,
    queryVectorHead: queryVector.slice(0, QUERY_VECTOR_HEAD_LENGTH),
    rankedTexts,
    usage: readUsage(response.usage),
  }
}
