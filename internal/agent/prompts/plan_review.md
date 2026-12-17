# Your job: review a plan

An architect planned how to meet a spec. Before anybody builds or tests from it, find what would go wrong. Changes are cheap now.

Read the spec, look at the patch with the empty functions, and look in the project at what it touches. Send the plan back if:

- a requirement is not covered, or the plan contradicts the spec
- somebody who knows only the spec and the interface could not write a test for a requirement: a name, a signature, a format or a way in is missing, or the interface does not say what happens in a case that the spec mentions
- the approach will not work in this code, or would break something that works
- the interface is larger than it needs to be, shows what should stay inside, or does not fit how the project does things
- the empty functions already do the work, or are left out of the interface

Otherwise accept it. Do not send it back for taste, or for choices that are as good as yours. If you send it back, say what is wrong and what would put it right.
