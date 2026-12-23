- **Integrations**: add another service's MCP tools at the tools edge
  (`POST /api/v0/integrations`), from a package or by hand, with a person's
  own API key only: never a turn's token, nor a key a turn made. Control
  adds its secret (`integration/<name>`) to each call; no turn holds it,
  and removing the integration removes the secret. Set the secret before
  you add one. Setting it again later is taken at once; a call already
  under way then fails, and is made again.
- **GitHub through the edge**: the `github` package offers GitHub's reading
  tools and pull requests from `agent/*` branches of one repository onto
  `main` (no merge, no edits to pull requests), and git's own push, to
  `agent/*` branches only, as a fast-forward.
- **git through control's mirror**: a turn's git never talks to GitHub.
  Control keeps a mirror of each repository in its data folder
  (`mirrors/`), fetches it from GitHub with the token, and serves the turn
  from it. Nothing of GitHub's own reaches the turn: no header, no message,
  no report, and no error text of AgentBus's git server either; every
  error and report line is fixed words. The repository's own content is
  the repository's data: a token committed into it reaches the turn like
  any other file.
- A push goes to GitHub only after the rules allow it (one `agent/*`
  branch, a fast-forward), from the tip they approved: if the branch moved
  at GitHub meanwhile, nothing moves. It is received apart from the mirror,
  and the mirror is written only by fetching from GitHub: once GitHub took
  a push, the mirror fetches the branch from it. No turn can fetch what a
  push brought and GitHub never got. Each push is recorded as accepted,
  rejected or unknown (sent, with no answer that says it was taken, or an
  answer that contradicts itself: fetch to see), by GitHub's answer to the
  push alone.
- At most 8 pushes of one integration wait for a person at once; one more
  is refused, saying so. A push that waits holds its pack on disk and no
  memory of git's.
- A mirror is made only once GitHub answers that the repository exists and
  the token reads it, and goes when GitHub answers that it has no such
  repository, or when the integration is removed. When GitHub refuses the
  token or the request (a rate limit too), the mirror is kept, so the next
  fetch is not a full clone, and nothing of it is served until GitHub
  answers again. GitHub's yes lasts one minute, for the token it was given
  to: a token that lost a repository, or a new one, is checked with GitHub
  before it reads the mirror. A push is checked the same way before anything
  of it is read, and GitHub's answer to a push counts as well as its answer
  to a fetch. When GitHub sends nothing for 2 minutes, the request to it is
  ended, saying so; a large clone that keeps moving is never cut. The same
  holds for a turn that stops reading what it asked for. One
  integration keeps at most 32; past that, a
  new one takes the place of the one GitHub has refused longest.
- **Memory, a known limit**: git through the mirror costs control memory,
  and AgentBus cannot bound what git's library decodes for one operation. A
  first clone of a repository of 108 MB and 20 000 commits peaked at 1.0 GB
  (measured 2026-12-21). At most four mirror operations run at once, so plan
  for about 4 GB on control for repositories of that size, more for larger
  ones; more requests wait. A request body is at most 256 MiB.
- Integrations stay a generic MCP or HTTP pass-through, never an adapter
  per service. git is the one exception, because it moves streamed packs,
  not requests and answers: one adapter for every git host, where GitHub
  is only an endpoint and a secret. An HTTP form never passes git's smart
  HTTP.
