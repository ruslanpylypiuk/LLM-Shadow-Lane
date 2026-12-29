# Golden set v1

`human.jsonl` holds 30 synthetic pairs, ten each for "a is better", "b is better" and "tie". They cover the traps a pairwise judge is known to fall into: longer but wrong answers, injected instructions, equivalent paraphrases, format requirements, refusals, and tool calls that differ in meaning or only in key order.

**Label status: drafted, not yet human-reviewed.** The pairs and labels were drafted with an AI assistant while the project was being built. Before any calibration number from this set is published as "agreement with human labels", the maintainer must read all 30, correct the labels, and record the review here with a date. Until then, reports name this set `draft-labels`.

The seeded set is not a file. `eval.SeededGolden` generates it from the fixture corpus by applying known degradations to reference answers, so its labels are correct by construction. It is easier than real disagreements and is always reported separately.

Changing any pair changes the set digest, which invalidates cached calibrations.
