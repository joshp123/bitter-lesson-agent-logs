# Renders the unified SKILL.md for either a local single-machine setup or a
# fleet setup searched over SSH.
{ pkgs, lib }:
{
  skillName ? "bitter-lesson-agent-logs",
  projectionDir ? "$HOME/.local/share/bitter-lesson-agent-logs/projection",
  searchHost ? null,
  humanLabel ? "human",
  rawDir ? null,
  extraNotes ? "",
}:
let
  template = builtins.readFile ../skills/bitter-lesson-agent-logs/SKILL.md;

  searchExample =
    if searchHost == null then
      "rg -i 'deploy' ${projectionDir}/conversation"
    else
      "ssh ${searchHost} \"rg -i 'deploy' ${projectionDir}/conversation\"";

  localDropSshNote =
    if searchHost == null then
      ""
    else
      "\nOn `${searchHost}` itself, drop the `ssh`.\n";

  t3SearchExample =
    if searchHost == null then
      "rg -i ' ${humanLabel} R[0-9]+: .*deploy' ${projectionDir}/conversation/*/t3"
    else
      "ssh ${searchHost} \"rg -i ' ${humanLabel} R[0-9]+: .*deploy' ${projectionDir}/conversation/*/t3\"";

  rawLogsSection =
    if rawDir == null then
      ""
    else
      ''

## Raw logs

The unmodified originals live at `${rawDir}/<machine>/<app>/<the app's own path>`.
They hold unmasked secrets: read them only for the exact original of a record
you have already found, and never print a secret.
'';

  extraNotesSection =
    if extraNotes == "" then
      ""
    else
      "\n${extraNotes}\n";

  rendered = builtins.replaceStrings
    [
      "name: bitter-lesson-agent-logs"
      "@PROJECTION_DIR@"
      "@SEARCH_EXAMPLE@"
      "@LOCAL_DROP_SSH_NOTE@"
      "@HUMAN_LABEL@"
      "@T3_SEARCH_EXAMPLE@"
      "@RAW_LOGS_SECTION@"
      "@EXTRA_NOTES@"
    ]
    [
      "name: ${skillName}"
      projectionDir
      searchExample
      localDropSshNote
      humanLabel
      t3SearchExample
      rawLogsSection
      extraNotesSection
    ]
    template;
in
pkgs.writeTextDir "SKILL.md" rendered
