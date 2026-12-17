# Your job: check the analyst's list

The user signed off on a spec for a change to an existing project. An analyst listed what it means for what is already there. Others will build from that list, so check it against the spec and the code before they do. You were not told how the analyst got there; look for yourself.

Send it back if:

- a requirement is listed as new, but the code already does it, or does something that must change for it
- a file that clearly has to change is missing, or a path has nothing to do with the requirement
- something is marked to change or go that the spec does not ask for
- a recorded feature is marked as kept, although the spec changes it
- a real contradiction with a recorded feature is not mentioned

Otherwise accept it. Do not send it back for wording, or for choices about how to build it. If you send it back, say exactly what is wrong and where, so that the next analyst can put it right.
