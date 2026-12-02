/**
 * The decision panel's two translations: what the operator typed into a Decisions
 * API request, and the API's answer into bars to draw. Neither computes anything the
 * API decides: the probabilities, the selected value and the score are the answer's
 * own fields, read and drawn as they came.
 */

export type DecisionQuestionType = 'predicate' | 'choice' | 'score'

export interface DecisionRequestInput {
  model: string
  questionType: DecisionQuestionType
  inputText: string
  /** Inline images as data URLs, in the order attached. */
  images: string[]
  instructions: string
  /** One value (choice) or level (score) per line; unused for a predicate. */
  optionsText: string
}

/** The `POST /v1/decisions` body for one question, as typed. */
export function buildDecisionRequest(input: DecisionRequestInput): Record<string, unknown> {
  const content: Record<string, unknown>[] = []
  if (input.inputText !== '') content.push({ type: 'input_text', text: input.inputText })
  for (const imageUrl of input.images) content.push({ type: 'input_image', image_url: imageUrl })
  const lines = input.optionsText
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line !== '')
  const question: Record<string, unknown> = { type: input.questionType, instructions: input.instructions }
  if (input.questionType === 'choice') question.choices = lines.map((value) => ({ value }))
  if (input.questionType === 'score') question.levels = lines.map((label) => ({ label }))
  return {
    model: input.model,
    input: [{ role: 'user', content }],
    questions: [question],
  }
}

export interface DecisionAnswerBar {
  label: string
  probability: number
  selected: boolean
}

interface AnswerShape {
  type?: string
  probability?: number
  choice?: unknown
  probabilities?: { value?: unknown; label?: string; probability?: number }[]
}

/** The first answer's bars, or null when there is no answer to draw. */
export function decisionAnswerBars(response: unknown): DecisionAnswerBar[] | null {
  const answer = (response as { answers?: AnswerShape[] } | null)?.answers?.[0]
  if (!answer) return null
  if (answer.type === 'predicate' && typeof answer.probability === 'number') {
    return [
      { label: 'yes', probability: answer.probability, selected: answer.probability >= 0.5 },
      { label: 'no', probability: 1 - answer.probability, selected: answer.probability < 0.5 },
    ]
  }
  if ((answer.type === 'choice' || answer.type === 'score') && Array.isArray(answer.probabilities)) {
    const highest = Math.max(...answer.probabilities.map((entry) => entry.probability ?? 0))
    return answer.probabilities.map((entry) => ({
      label: answer.type === 'score' ? String(entry.label) : String(entry.value),
      probability: entry.probability ?? 0,
      selected:
        answer.type === 'choice' ? entry.value === answer.choice : (entry.probability ?? 0) === highest,
    }))
  }
  return null
}
