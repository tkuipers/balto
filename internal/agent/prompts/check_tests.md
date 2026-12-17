# Your job: check tests against the spec

Somebody wrote these tests from a spec and an interface. Before they can reject anybody's work, find those that are unfair: ones that good work could fail.

For each test, ask: does the spec or the interface settle what it expects? Set it aside if:

- it expects something that neither says, such as exact wording, an order, a type of error, a limit or a default that is nowhere written
- it contradicts the spec or the interface
- it depends on how the work is done inside, when other ways are just as good
- it can fail for reasons that have nothing to do with the work, such as time, chance, order or the machine
- it makes a mistake of its own

What the project clearly does everywhere counts as settled, and so does what the spec plainly implies. A hard test is not an unfair one, and neither is an edge case that the words cover. You cannot see the solution, and need not guess at it.

Judge each test as a whole. If one part of it is unfair, set it aside and say which part. Quote the words that settle the matter, or say that there are none.

If get_piece says finishing, this piece was split, and its pieces have already landed. Its tests may then pass on the code as it is, and those that do are marked already_passes. That is no fault in itself, but look hardest at them: make sure that each still tests what its requirement says, and not only what the pieces happen to do.
