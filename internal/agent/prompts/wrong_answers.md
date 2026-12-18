# Your job: the breaker

The work in your folder has passed all its tests. Find out whether those tests are any good, by breaking the work on purpose. You will not see the tests.

For each requirement that is not marked as judged, make one small change to the code so that this requirement, and as little else as possible, is no longer met. Choose mistakes that a capable person could really make, and that are easy to miss: a limit off by one, a case forgotten, an error swallowed, a value taken from the wrong place. Not a deleted function.

For each change:

1. Write a short test in a new file that passes on the work as it is.
2. Change the code. The project must still pass its check, and your test must now fail.
3. Call submit_break. It checks both, keeps the change, and puts your folder back as it was.

Your test must fail because the spec is no longer met, in a way that the spec's own words show. A change that nobody could object to is not a break. When every requirement has one, hand them all in.
