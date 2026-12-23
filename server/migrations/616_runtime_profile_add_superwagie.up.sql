-- Add SuperWagie (犇马) as a first-party protocol family. Its backend drives
-- the app's local Web UI server over HTTP instead of spawning a CLI, so it is
-- registered as a runtime profile protocol_family like any other family.
-- NOT VALID preserves historical-row tolerance while enforcing the expanded
-- whitelist for new rows.
ALTER TABLE runtime_profile DROP CONSTRAINT IF EXISTS runtime_profile_protocol_family_check;

ALTER TABLE runtime_profile ADD CONSTRAINT runtime_profile_protocol_family_check
    CHECK (protocol_family IN (
        'claude',
        'codebuddy',
        'codex',
        'copilot',
        'opencode',
        'codearts',
        'deveco',
        'openclaw',
        'hermes',
        'pi',
        'cursor',
        'kimi',
        'reasonix',
        'dsh',
        'kiro',
        'antigravity',
        'qoder',
        'qoderclicn',
        'traecli',
        'grok',
        'qwen',
        'qwenpaw',
        'mcode',
        'dim',
        'zeroclaw',
        'superwagie'
    )) NOT VALID;
