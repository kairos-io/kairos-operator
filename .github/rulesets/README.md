# Repository rulesets

GitHub keeps rulesets in the repository settings, not in git. The files in this
directory hold the expected state of the rulesets an administrator keeps in
place, so that a change in the settings can be compared with git and a lost
ruleset can be imported again (Settings, Rules, Rulesets, New ruleset, Import a
ruleset). A file here does not enforce anything by itself: an administrator
applies it in the settings.

- `org-main.json` is a copy of the `main` ruleset that the `kairos-io`
  organization applies to every repository. Only organization administrators
  can open it in the settings, so the copy is here for everyone else. It
  requires one approval, a review from the code owners (the maintainers, see
  `.github/CODEOWNERS`), and a new approval after every push to the pull
  request.
- `main.json` is the ruleset of this repository for the default branch. It
  repeats the pull request rule of the organization ruleset. Where two rulesets
  disagree, the stricter rule applies, so a copy that is weaker than the
  organization one has no effect.

`make test-rulesets` fails when a pull request rule in these files drops one of
the three review requirements. When a ruleset changes in the settings, change
its file in the same pull request.
