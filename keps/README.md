# DRA CPU Driver design proposals (KEPs)

KEPs record nontrivial design decisions for the DRA CPU driver:
the problem, the chosen approach, and crucially why alternatives were discarded.
The goal is to consolidate knowledge, with the leanest practical possible approach.
The documents must be timeless, e.g. as generic and accurate as possible and not
related (within reason) to a given point in time.
In other words, we want the design documents to still be useful and accurate years
after their creation.

The process is intentionally and heavily inspired from [Kueue's trimmed KEP approach](https://github.com/kubernetes-sigs/kueue/pull/401),
not the full Kubernetes enhancement process.
See [issue #216](https://github.com/kubernetes-sigs/dra-driver-cpu/issues/216) for the motivation.

KEP originally stand for "Kubernetes Enhancement Proposal"
We reuse the name despite is not really about Kubernetes core anymore to avoid
introducing a new name for basically the same flow and artifacts.
Strictly speaking, "EP" (Ehnancement Proposal) would be more fitting and correct.

Note our process doesn't use separate metadata for KEP categorization (e.g. kep.yaml
or PRR metadata). A subset of metadata is incorporated in our version of the
KEP template.

In general, though, we strive to close our KEP template as close as possible to
u/s core kubernetes, updating periodically as needed.

## Issue, KEP, or implementation PR?

It's always advisable to file an **issue** to report a bug, describe a use case,
request a feature, or ask a design question.
An issue is a good place to agree on the scope before writing a KEP.

On the other hand, unless a change is obvious or already agreed upon, filing
a nontrivial PR may require a retroactive issue to describe the problem.
Cleanup PRs may get a easier pass but it's still advisable to discuss them somehow.
(slack is fine!)

**PLEASE BE AWARE** we may get wrong at times, despite all the best effort.
A change may start with the issue and PR, and during the implementation review
we may figure out a more detailed design is required, which will make us go
back to a KEP. We expect this to be rare, but may happen. Please account for that.

Before the DRA CPU driver reaches general availability (GA), KEPs are optional
but recommended for nontrivial design changes. After GA, they are strongly
recommended for those changes.

Examples of changes that benefit from a KEP include:

- New or substantial changes to existing public APIs or semantics.
- Changes which impact significantly the scope of the driver: new big features,
  or user-visible changes.
- Changes to CPU allocation algorithms.
- Changes requiring users to plan migration, upgrade, or rollback, beyond a
  routine dependency or packaging update.
- Designs with significant cross-component interactions or competing approaches
  whose rationale would otherwise be spanning multiple issues or PRs.

Scoped extensions of an existing design can update its KEP instead of creating
another one.
Note, however, that impact and size of a change are not always strongly correlated

When a KEP is **NOT** needed? some common examples are:

- Bug fixes that restore documented behavior without changing APIs.
- Refactoring, performance improvements, or test changes that preserve existing
  behavior.
- Documentation corrections, routine dependency updates, and packaging fixes
  without new compatibility or operational consequences.
- Small, additive changes whose behavior and rationale fit clearly in the issue
  or PR and do not introduce a substantial design choice.
- Test additions to fill coverage gaps.

Rule of thumb: a KEP is usually not needed for changes that preserve documented
user-visible behavior, APIs, and upgrade paths.

**NOTE**: Maintainers reserve the right to make judgement calls, respecting the
contributor time and effort, striving to best serve the project.
We expect and strive to make maintainers, reviewers and contributors to settle
the borderline cases in the issue or PR.

It's worth reiterating the goal of this process is to consolidate documentation
and the project health, not process for the sake of process: if the design is
already clear and acknowledged, do not open an issue just to satisfy a checklist,
you can file a PR referring the existing agreement (e.g. links to issues or slack
or mail threads).
However, please do search existing issues, KEPs, and PRs before starting.

## Contributor checklist

Unless there's a clear and strong reason to diverge from these steps,
we expect this pattern to be followed for all the KEP work:

1. Open or reuse an issue describing the problem. Use its number for the KEP.
1. Copy [NNNN-template](NNNN-template/) to `keps/<issue-number>-<short-name>/`.
   Fill in the metadata section and content in `README.md`. Keep the status
   `provisional` while the design is being discussed. Use one of
   `provisional`, `implementable`, `implemented`, `deferred`, `rejected`,
   `withdrawn`, or `replaced`.
1. Open a design PR linked to the issue. Start with the problem, scope, and main
   choices; mark unresolved questions rather than make guesses.
   A draft does not need to settle every implementation detail, this is what review
   is for.
1. Use normal PR review and repository ownership rules. Revise the document as
   discussion resolves questions. Set the status to `implementable` when the
   design is agreed and ready to implement. Merging that design records agreement
   on the approach, not a promise to deliver it in a particular release.
1. Link implementation PRs to the KEP and issue. Update the KEP when implementation
   or review changes a design decision. Set the status to `implemented` when the
   agreed scope is delivered, and link the relevant PRs in its history. Use
   `withdrawn` if the proposal will not proceed, recording why.

The `Latest milestone` field is optional. If used, it records the most recent
milestone with work toward delivery, but it is not a promise to deliver in that
milestone.

Use relative Markdown links for `See also` and `Replaces`, or `—`
when there are none. Link implementation PRs in the KEP's Implementation History,
where their context can be recorded.

Existing reviewers and maintainers will take care of KEP review; IOW, there's no
no separate review committee. Likewise, there's no, release signoff, or graduation
checklist, because DRA CPU driver doesn't need them yet.

Make sure the KEP text is accurate, because it will be treated as source of truth.
KEPs must be self sufficient: don't depend on github comments or git log messages.
Rejected alternatives are very important. Please make sure to keep the notes
accurate about why we decided against.
If a decision was made in Slack or a meeting, summarize it in the KEP (see self-sufficiency)
and link the source when available, so full context is at hand.
If no public record is available, please just do write a note about it.

KEPs are design decisions and blueprints, not user docs. While user stories are critical,
we do need to keep user and developer documentation in [docs/](../docs/), link to it,
and update it with implementation. KEPs provide more depth to docs, but not replace them.

### KEP table of contents

The `mdformat` pre-commit hook formats Markdown and regenerates the table of
contents in KEP READMEs. To update a KEP after changing its headings or Markdown,
run the hook on that README:

```bash
pre-commit run mdformat --files keps/1234-short-name/README.md
```

The hook formats the whole file and writes changes in place. For KEPs, it
translates the standard `<!-- toc -->` markers to the `mdformat-toc` markers
while formatting, then restores the standard markers.

## Retroactive KEPs

A useful design record can be written after code has merged or shipped.
Use a retroactive KEP when an existing mechanism has important invariants or decisions
that are hard to recover from issues and review threads.
It's a judgement call for contributors about when to file them.
Other than that, the process for retroactive KEP is basically the same as regular KEPs.

When filing a retroactive KEP, reuse the original issue where practical, or open
a documentation issue. Use the actual date the KEP is written, mark it as retroactive
in the summary, and link the implementation PRs and known discussions.
Describe the original design and the followups, improvements and fixes separately.
Use `implemented` for an already implemented design, subject to normal review of
the accuracy of the record.
