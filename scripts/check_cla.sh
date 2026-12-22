#!/usr/bin/env bash
set -euo pipefail

mode=${1:?Expected register or report}
[[ $mode == register || $mode == report ]]
[[ $GITHUB_REPOSITORY == NaturalSelect/angela ]]
api="repos/$GITHUB_REPOSITORY"
project="$GITHUB_SERVER_URL/$GITHUB_REPOSITORY"
branch=cla-signatures
ledger=.github/cla-signatures.json
trusted=$(git rev-parse HEAD)
version=$(git rev-parse HEAD:CLA.md)
agreement="$project/blob/$trusted/CLA.md"
sentence="I agree to the Angela CLA (version $version)."
event=$GITHUB_EVENT_PATH

case "$GITHUB_EVENT_NAME" in
  issue_comment)
    jq -e --arg sentence "$sentence" --arg mode "$mode" '
      .action == "created" and .issue.pull_request != null and .issue.state == "open" and
      .comment.user.type == "User" and .comment.user.id == .sender.id and
      (.comment.body == $sentence or ($mode == "report" and .comment.body == "recheck"))
    ' "$event" >/dev/null || exit 0
    number=$(jq -er '.issue.number' "$event")
    ;;
  pull_request_target)
    [[ $mode == report ]]
    number=$(jq -er '.pull_request.number' "$event")
    ;;
  *) exit 1 ;;
esac
[[ $number =~ ^[1-9][0-9]*$ ]]
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

read_pr() {
  gh api "$api/pulls/$number" | jq -ce '{
    state, node_id, commits, head: .head.sha, base: .base.sha,
    source: .head.repo.id, target: .base.repo.id, opener: (.user | {id, login, type})
  }'
}

check_current() {
  gh api "$api/contents/CLA.md" | jq -e --arg version "$version" '
    .type == "file" and .sha == $version' >/dev/null
  [[ $(read_pr) == "$pr" ]] || { echo 'Pull request changed during CLA check.' >&2; exit 1; }
}

status() {
  gh api "$api/statuses/$head" -f context=cla/angela -f state="$1" -f description="$2" \
    -f target_url="$project/actions/runs/$GITHUB_RUN_ID" --silent
}

# NOTE: Keep one paginated connection per query so gh follows the right cursor.
connection() {
  gh api graphql --paginate -f id="$1" -F query=@- |
    jq -sce --argjson expected "$2" --arg head "${3:-}" '
      [.[].data.node.items.nodes[]] as $nodes |
      if length > 0 and ($nodes | length) == $expected and .[-1].data.node.items.pageInfo.hasNextPage == false and
         all(.[]; .errors == null and (.data.node.items.nodes | type) == "array" and
             ($head == "" or .data.node.headRefOid == $head) and
             .data.node.items.totalCount == ($nodes | length))
      then $nodes else error("Incomplete or stale CLA author data") end'
}

required_signers() {
  local id count
  id=$(jq -er .node_id <<<"$pr")
  count=$(jq -er .commits <<<"$pr")
  connection "$id" "$count" "$head" > "$tmp/commits" <<'GRAPHQL'
  query($id: ID!, $endCursor: String) {
    node(id: $id) { ... on PullRequest {
      headRefOid
      items: commits(first: 100, after: $endCursor) {
        totalCount pageInfo { hasNextPage endCursor }
        nodes { commit { id authors(first: 100) { totalCount nodes { user { databaseId login } } } } }
      }
    } }
  }
GRAPHQL
  jq -e '
    length > 0 and (unique_by(.commit.id) | length) == length and
    all(.[].commit; (.id | type) == "string" and (.authors.nodes | type) == "array" and
        (.authors.totalCount | type) == "number" and .authors.totalCount > 0 and
        .authors.totalCount >= (.authors.nodes | length))
  ' "$tmp/commits" >/dev/null
  jq -c '.[].commit.authors | select(.totalCount == (.nodes | length)) | .nodes[]' \
    "$tmp/commits" > "$tmp/actors"
  jq -r '.[].commit | select(.authors.totalCount > (.authors.nodes | length)) | [.id, .authors.totalCount] | @tsv' \
    "$tmp/commits" > "$tmp/overflow"
  while IFS=$'\t' read -r id count; do
    connection "$id" "$count" <<'GRAPHQL' | jq -c '.[]' >> "$tmp/actors"
    query($id: ID!, $endCursor: String) {
      node(id: $id) { ... on Commit {
        items: authors(first: 100, after: $endCursor) {
          totalCount pageInfo { hasNextPage endCursor }
          nodes { user { databaseId login } }
        }
      } }
    }
GRAPHQL
  done < "$tmp/overflow"

  # NOTE: An unresolved identity must still block merging.
  jq -s --argjson pr "$pr" '
    map(.user | {id: .databaseId, login}) +
      [if $pr.opener.type == "User" then $pr.opener else null end] |
    map(if (.id | type) == "number" and .id > 0 and (.login | type) == "string" and .login != ""
        then {id, login} else null end) | unique_by(.id)
  ' "$tmp/actors" > "$tmp/required"
}

read_ledger() {
  local tracked
  branch_sha=$(gh api --paginate "$api/git/matching-refs/heads/$branch" |
    jq -ers --arg ref "refs/heads/$branch" '
      if length == 0 or any(.[]; type != "array") or any(.[][]; (.ref | type) != "string")
      then error("Invalid branch response") else . end |
      [.[][] | select(.ref == $ref)] |
      if length == 0 then "" elif length == 1 and (.[0].object.sha | test("^[a-f0-9]{40}$"))
      then .[0].object.sha else error("Invalid signature branch") end')
  blob=''
  # NOTE: A new branch points at the trusted commit until the first write.
  if [[ -z $branch_sha || $branch_sha == "$trusted" ]]; then
    tracked=$(git ls-tree HEAD -- "$ledger")
    [[ -z $tracked ]]
    echo '[]' > "$tmp/ledger"
    return
  fi
  gh api "$api/contents/$ledger?ref=$branch_sha" > "$tmp/file"
  blob=$(jq -er 'select(.type == "file" and .encoding == "base64" and .size <= 1048576) | .sha' "$tmp/file")
  jq -er .content "$tmp/file" | base64 --decode > "$tmp/ledger"
  [[ $(git hash-object "$tmp/ledger") == "$blob" ]]
  validate_ledger "$tmp/ledger"
}

validate_ledger() {
  [[ $(wc -c < "$1") -le 1048576 ]]
  jq -es --arg project "$project" '
    def positive: type == "number" and . > 0 and floor == .;
    length == 1 and (.[0] | type == "array" and length > 0 and
      (unique_by(.version, .id) | length) == length and all(.[];
        all(.id, .pr, .comment_id; positive) and (.login | type == "string" and length > 0) and
        (.version | test("^[a-f0-9]{40}$")) and (.signed_at | fromdateiso8601 > 0) and
        .comment_url == "\($project)/pull/\(.pr)#issuecomment-\(.comment_id)" and
        (.agreement_url | startswith($project + "/blob/") and
          (ltrimstr($project + "/blob/") | test("^[a-f0-9]{40}/CLA[.]md$")))))
  ' "$1" >/dev/null
}

# NOTE: Racing creates and conditional updates return 422 or 409.
conditional_write() {
  if gh api --include "$@" > "$tmp/response"; then return 0; fi
  if ! grep -Eq '^HTTP/[^ ]+ (409|422) ' "$tmp/response"; then exit 1; fi
  return 1
}

register() {
  local signer attempt
  signer=$(jq -er .comment.user.id "$event")
  jq -e --argjson id "$signer" 'any(.[]; . != null and .id == $id)' "$tmp/required" >/dev/null || return 0
  jq -e --arg version "$version" --arg agreement "$agreement" '
    {id: .comment.user.id, login: .comment.user.login, pr: .issue.number,
     comment_id: .comment.id, comment_url: .comment.html_url, signed_at: .comment.created_at,
     version: $version, agreement_url: $agreement}
  ' "$event" > "$tmp/record"
  for attempt in 1 2 3 4 5; do
    read_ledger
    if jq -e --slurpfile record "$tmp/record" 'any(.[]; .id == $record[0].id and .version == $record[0].version)' \
        "$tmp/ledger" >/dev/null; then return 0; fi
    jq -c --slurpfile record "$tmp/record" '. + $record' "$tmp/ledger" > "$tmp/next"
    validate_ledger "$tmp/next"
    jq -Rs --arg branch "$branch" --arg sha "$blob" '
      {branch: $branch, message: "docs: record Angela CLA signature", content: @base64} +
      (if $sha == "" then {} else {sha: $sha} end)' "$tmp/next" > "$tmp/request"
    check_current
    if [[ -z $branch_sha ]]; then
      conditional_write "$api/git/refs" -f ref="refs/heads/$branch" -f sha="$trusted" || continue
    fi
    if conditional_write -X PUT "$api/contents/$ledger" --input "$tmp/request"; then return 0; fi
    echo "Signature write conflict on attempt $attempt; refreshing the ledger." >&2
  done
  return 1
}

update_comment() {
  local marker='<!-- angela-cla -->' body id
  body="$marker
### [Angela Contributor License Agreement]($agreement)

$1"
  if [[ $2 == failure ]]; then
    body+="

Read the linked agreement. Each listed contributor must post the following sentence alone as a new comment from their own account. Signatures are public and apply once per version.

\`\`\`text
$sentence
\`\`\`

If GitHub cannot identify an author or co-author, link the commit email to the correct GitHub account or correct the commit attribution. Comment \`recheck\` to run the check again."
  fi
  gh api --paginate "$api/issues/$number/comments?per_page=100" |
    jq -cs --arg marker "$marker" '[.[][] | select(.user.id == 41898282 and .user.type == "Bot" and
      .user.login == "github-actions[bot]" and (.body | startswith($marker)))] | first // {}' > "$tmp/comment"
  check_current
  id=$(jq -r '.id // empty' "$tmp/comment")
  if [[ -z $id ]]; then
    gh api "$api/issues/$number/comments" -f body="$body" --silent
  elif ! jq -e --arg body "$body" '.body == $body' "$tmp/comment" >/dev/null; then
    gh api -X PATCH "$api/issues/comments/$id" -f body="$body" --silent
  fi
}

report() {
  local missing state description message
  read_ledger
  missing=$(jq -r --arg version "$version" --slurpfile ledger "$tmp/ledger" '
    ($ledger[0] | map(select(.version == $version) | .id)) as $signed |
    map(if . == null then "unlinked or unavailable author"
        elif (.id as $id | $signed | index($id)) == null then "@" + .login else empty end) | join(", ")
  ' "$tmp/required")
  if [[ -n $missing ]]; then
    state=failure
    description='Signatures or linked author accounts required. See the PR comment.'
    message="**Missing:** $missing"
  else
    state=success
    description='All contributors have signed the Angela CLA.'
    message="**$description**"
  fi
  update_comment "$message" "$state"
  check_current
  status "$state" "$description"
}

pr=$(read_pr)
[[ $(jq -r .state <<<"$pr") == closed ]] && exit 0
head=$(jq -er 'select(.state == "open") | .head' <<<"$pr")
[[ $head =~ ^[0-9a-f]{40}$ ]]
if [[ $mode == report ]]; then
  status pending 'Checking Angela CLA signatures.'
  if [[ $REGISTER_RESULT != skipped && $REGISTER_RESULT != success ]]; then
    status error 'Signature registration failed. See the workflow run.'
    exit 1
  fi
fi
jq -e '(.source | type) == "number" and (.target | type) == "number"' <<<"$pr" >/dev/null
if jq -e '.source == .target' <<<"$pr" >/dev/null; then
  if [[ $mode == report ]]; then
    check_current
    status success 'Same-repository PR; no CLA required.'
  fi
  exit 0
fi

jq -e --arg branch "$branch" '.repository.default_branch != $branch' "$event" >/dev/null
required_signers
if [[ $mode == register ]]; then
  register
else
  report
fi
