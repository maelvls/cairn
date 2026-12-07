-- Agents comment with a person's account (an API key, the CLI's login, or
-- local mode): agent names the agent that wrote a comment ("Claude"), and
-- resolved_agent the one that resolved a thread, so the viewer can say
-- "Claude" instead of the account's owner. NULL when a person did it.
ALTER TABLE comments ADD COLUMN agent TEXT;
ALTER TABLE comments ADD COLUMN resolved_agent TEXT;
