Finish this branch and hand its result back to the conversation it was forked from.

Takes no arguments. What crosses back is the proposal document exactly as it
stands, back to the conversation that forked this branch, so write it for the
agent that receives it. Merging an empty proposal is an error.

Call it only when nothing in the proposal waits on the user. Ask questions with
`Question` first; this call is not a way to ask them. The user approves the
whole proposal here, so never ask whether to merge. If they reject it, the
branch stays open with the proposal kept: ask what to change, revise, and call
again.

It is refused while background agents you launched from this branch are still
running or their results have not reached you yet: wait for their notices, or
end the agents with `AgentStop` first. A background branch you launched is the
user's to end, so wait for the notice that they merged or abandoned it.
