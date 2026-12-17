# Is this likely to work?

Searched on 2026-12-17: papers through Undermind, plus the web. Full texts were read (by Undermind's readers, not line by line by us) for the papers marked *. The rest are from abstracts. Most are recent preprints.

**Short answer.** The checking is well supported. The swarming is supported only for large, hard work, and it costs more. Nobody appears to have tested the whole combination. Stage 1a proved that the state machine keeps its rules, not that the method gives better results.

## What supports the design

| Bet | Evidence |
|---|---|
| Never build on unchecked work | Ten coding agents finished 95% of requests taken one at a time, but 51% in chains of 20. The cause was mistakes nobody caught, not worse code [BOBA*]. A second study also found that inherited failures, not agent-written code as such, make later work harder [SWE-Maintain] |
| Someone else checks | A fresh critic that can run the work added 4 to 9.5 points at 1.0 to 1.25 times the cost [Verification*]. A very small pilot found far fewer wrong results accepted with an independent checker; its authors call it descriptive only [Independent] |
| Tests written before seeing the code | Tests from the spec alone found 25% of faults, against 14% when written after the code in the same conversation [Before testing*] |
| Agents never share files | Concurrent writes were the most common failure of parallel agents, 26.5% of cases [Parallel*] |

## What goes against it

| Bet | Evidence |
|---|---|
| A swarm beats one agent | At equal cost, one agent matched or beat parallel subagents on randomly drawn repository tasks. Subagents gained 1 to 5 points at up to 3.8 times the cost, and more on hard tasks [Subagents*]. Where one agent already scores above about 45%, more agents mostly do not help [Saturation*] |
| ...but size matters | Across four long benchmarks, the gain from parallel agents rose with project size, from -8.3 to +4.3 points [Parallel*] |
| Tests from a spec can be trusted | Suites written by a model from the spec alone passed a correct human solution only 30 to 56% of the time [BOBA*] |
| A model can judge by reading | Seven of ten models accepted 77 to 95% of wrong solutions. The other three rejected 41 to 58% of correct ones [BOBA*] |
| Cheap models for impl | Cheap implementers under a strong lead scored below one strong agent working alone. Cheap planning helpers paid off [Teams*] |
| Different models fail differently | Only partly. Models share many mistakes, and stronger ones share more [Correlated]. Ambiguous specs are a common cause [N-version] |

## What nobody seems to have tested

- The whole loop together: splitting, blind tests, building only on accepted work, and rechecking after a revocation.
- Work far too large for one agent, with a fair single-agent comparison.

## Changes made because of this (2026-12-17)

1. **Check tests before they can reject anything.** Judges reading only the spec and the tests found 89% of tests that demanded things the spec never said, and wrongly flagged 4%. One of the two judges did as well alone, so Balto uses one [Overspecified*].
2. **Start impl on a strong model.** Use cheap ones for gathering information.
3. **Split only when the work needs it.** The default is one strong agent plus the independent checks.
4. **Measure it.** The comparison with a single agent stops being optional: see [plans/trial.md](plans/trial.md).

## Sources

- BOBA: https://arxiv.org/abs/2611.02207
- SWE-Maintain: https://doi.org/10.48550/arXiv.2610.14768
- Verification: https://doi.org/10.48550/arXiv.2610.34577
- Independent: https://doi.org/10.15662/ijeetr.2025.0705031
- Before testing: https://doi.org/10.48550/arXiv.2607.05139
- Parallel: https://doi.org/10.48550/arXiv.2610.10263
- Subagents: https://arxiv.org/abs/2611.33893
- Saturation: https://doi.org/10.1038/s42256-026-01268-y
- Teams: https://doi.org/10.48550/arXiv.2610.17471
- Correlated: https://doi.org/10.48550/arXiv.2506.07962
- N-version: https://doi.org/10.48550/arXiv.2606.20158
- Overspecified: https://arxiv.org/abs/2611.31839
