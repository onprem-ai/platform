import { describe, expect, it } from 'vitest'
import { buildDecisionRequest, decisionAnswerBars } from './playground-decisions'

describe('buildDecisionRequest', () => {
  it('sends a choice with one value per non-empty line and the images after the text', () => {
    const body = buildDecisionRequest({
      model: 'jev-27b-vl',
      questionType: 'choice',
      inputText: 'Customer: charged twice.',
      images: ['data:image/png;base64,aGk='],
      instructions: 'Which team?',
      optionsText: 'billing\n\n shipping \n',
    })
    expect(body).toEqual({
      model: 'jev-27b-vl',
      input: [
        {
          role: 'user',
          content: [
            { type: 'input_text', text: 'Customer: charged twice.' },
            { type: 'input_image', image_url: 'data:image/png;base64,aGk=' },
          ],
        },
      ],
      questions: [{ type: 'choice', instructions: 'Which team?', choices: [{ value: 'billing' }, { value: 'shipping' }] }],
    })
  })

  it('sends a predicate without values and a score with its levels', () => {
    const predicate = buildDecisionRequest({
      model: 'm', questionType: 'predicate', inputText: 'x', images: [], instructions: 'q', optionsText: 'a\nb',
    })
    expect(predicate.questions).toEqual([{ type: 'predicate', instructions: 'q' }])
    const score = buildDecisionRequest({
      model: 'm', questionType: 'score', inputText: 'x', images: [], instructions: 'q', optionsText: 'low\nhigh',
    })
    expect(score.questions).toEqual([{ type: 'score', instructions: 'q', levels: [{ label: 'low' }, { label: 'high' }] }])
  })
})

describe('decisionAnswerBars', () => {
  it('draws a predicate as yes and no', () => {
    expect(decisionAnswerBars({ answers: [{ type: 'predicate', probability: 0.9 }] })).toEqual([
      { label: 'yes', probability: 0.9, selected: true },
      { label: 'no', probability: expect.closeTo(0.1, 10), selected: false },
    ])
  })

  it('draws a choice with the answer\'s own selected value', () => {
    const bars = decisionAnswerBars({
      answers: [{
        type: 'choice', choice: 'billing',
        probabilities: [{ value: 'billing', probability: 0.997 }, { value: 'shipping', probability: 0.003 }],
      }],
    })
    expect(bars?.map((bar) => [bar.label, bar.selected])).toEqual([['billing', true], ['shipping', false]])
  })

  it('draws a score by its level labels', () => {
    const bars = decisionAnswerBars({
      answers: [{ type: 'score', score: 1.2, probabilities: [
        { label: 'low', value: 0, probability: 0.2 }, { label: 'high', value: 1, probability: 0.8 },
      ] }],
    })
    expect(bars?.map((bar) => bar.label)).toEqual(['low', 'high'])
  })

  it('draws nothing before an answer arrives', () => {
    expect(decisionAnswerBars(null)).toBeNull()
    expect(decisionAnswerBars({ answers: [] })).toBeNull()
  })
})
