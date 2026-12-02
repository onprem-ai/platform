/**
 * MiniMax H3 T2VA examples following the official prompt-writing guide's
 * three-field structure. These examples are original; the structure and field
 * names come from MiniMax-AI/MiniMax-H3 skills/h3-prompt-writing/references/base-en.txt.
 */
import type { PlaygroundPromptExample } from '@/components/playground/playground-prompt-examples'

export const PLAYGROUND_H3_VIDEO_PROMPTS: PlaygroundPromptExample[] = [
  {
    theme: 'Cinematic',
    prompt: `integrated_multimodal_description: [Shot 1] Live-action, cinematic. A low tracking shot follows a red fox trotting through a snow-covered pine forest at dawn. Powder scatters from its paws while pale sunlight cuts through drifting mist. The fox pauses, turns toward a distant sound, then bounds across a frozen stream as the camera rises into a wide aerial view.

overall_soundscape: Crisp snow crunches in sync with each pawstep, soft winter wind moves through the pines, and ice gives a quiet creak beneath the crossing fox.

non_diegetic_music: A restrained orchestral theme with warm strings and a single French horn, building gently during the aerial reveal.`,
    description: 'A single continuous wildlife shot with precise movement and natural synchronized sound.',
  },
  {
    theme: 'Cinematic',
    prompt: `integrated_multimodal_description: [Shot 1] Live-action neo-noir. A woman in a yellow raincoat walks beneath flickering signs in a narrow neon-lit alley at night. The camera tracks backward at eye level as rain beads on her coat and ripples through puddles. A delivery bicycle crosses behind her. She stops under a red sign and looks up as its light stabilizes.

overall_soundscape: Steady rainfall, footsteps splashing in shallow puddles, a bicycle bell passing from left to right, and the electric buzz of the sign fading when it stabilizes.

non_diegetic_music: Sparse analog synthesizer pulses with a low sustained bass note.`,
    description: 'Neon, rain, reflections, and directional city audio in one controlled tracking shot.',
  },
  {
    theme: 'Dialogue & Performance',
    prompt: `integrated_multimodal_description: [Shot 1] Photorealistic medium two-shot inside a quiet neighborhood bakery before opening. An older baker slides a warm loaf across the wooden counter to a young apprentice and says in English, "Listen to the crust." The apprentice gently presses it; the loaf crackles, and both smile. Morning light glows through flour dust in the air.

overall_soundscape: The baker's calm voice and the apprentice's soft laugh are clear and centered, with synchronized bread-crust crackling, a distant oven fan, and faint street ambience outside.

non_diegetic_music: No music.`,
    description: 'Short English dialogue with visible interaction and a specific synchronized sound cue.',
  },
  {
    theme: 'Dialogue & Performance',
    prompt: `integrated_multimodal_description: [Shot 1] Intimate live-action close-up of a jazz singer on a small club stage under one warm spotlight. She leans toward a vintage microphone and softly sings in English, "Meet me where the city lights become stars." The camera slowly arcs around her as the final word trails off and she closes her eyes.

overall_soundscape: The singer's close, breathy vocal remains synchronized with her lips; quiet room reverb, a brushed snare, and soft audience movement fill the club.

non_diegetic_music: A slow upright-bass and brushed-drum jazz accompaniment performed within the scene.`,
    description: 'A compact vocal performance emphasizing lip synchronization and room acoustics.',
  },
  {
    theme: 'Nature & Atmosphere',
    prompt: `integrated_multimodal_description: [Shot 1] Photorealistic macro cinematography. A green tree frog rests on a rain-covered leaf in a tropical forest. One water droplet gathers at the leaf tip, reflects the canopy, then falls in slow motion. The frog blinks and makes a single leap to the next leaf as the camera follows with shallow depth of field.

overall_soundscape: Layered rainforest insects, light rain tapping broad leaves, one resonant droplet impact, and a soft leaf rustle synchronized with the frog's landing.

non_diegetic_music: Minimal glassy ambient tones, nearly imperceptible beneath the forest.`,
    description: 'Macro motion, a clear action beat, and detailed environmental audio.',
  },
  {
    theme: 'Product & Design',
    prompt: `integrated_multimodal_description: [Shot 1] Premium studio product film. A matte-black mechanical watch floats above dark stone while a narrow band of light travels across its brushed metal case. The camera makes a slow half-orbit. The crown turns by itself, the second hand begins moving, and fine condensation beads roll away from the crystal.

overall_soundscape: A precise crown click, subtle mechanical winding, a crisp ticking rhythm, and tiny water droplets contacting stone.

non_diegetic_music: Clean minimalist electronic tones with a deep, controlled impact when the second hand starts.`,
    description: 'A polished product reveal driven by material detail and precise mechanical audio.',
  },
  {
    theme: 'Animation',
    prompt: `integrated_multimodal_description: [Shot 1] Handcrafted claymation in a cozy miniature kitchen. A tiny blue robot struggles to lift an oversized strawberry onto a cake. Its feet skid across the counter, it regains balance, and with one final push the strawberry lands perfectly on top. The robot raises both arms in triumph while the camera pushes closer.

overall_soundscape: Soft rubbery footsteps, tiny servo whirs synchronized with each movement, a gentle cake squish when the strawberry lands, and one cheerful electronic chirp.

non_diegetic_music: Playful pizzicato strings that pause during the final push and resolve with a bright chord.`,
    description: 'A simple animated story arc with tactile motion and tightly timed comic sound.',
  },
  {
    theme: 'Music & Rhythm',
    prompt: `integrated_multimodal_description: [Shot 1] Energetic documentary-style footage at a sunset rooftop percussion session. Four musicians form a circle with hand drums and shakers. The camera moves between their hands and smiling faces. Each player joins the rhythm in sequence until all four perform together, ending on one unified final strike.

overall_soundscape: Every visible drum hit and shaker movement is rhythmically synchronized, with open rooftop air, distant city traffic, and the musicians calling encouragement to one another.

non_diegetic_music: No added music; the on-screen percussion performance is the complete score.`,
    description: 'Rhythmic multi-subject action where visible performance and generated audio must agree.',
  },
]
