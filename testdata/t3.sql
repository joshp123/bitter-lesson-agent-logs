-- A synthetic T3 database (statev2) holding the tables the shipper copies, with only the
-- columns it reads. Its environment id goes in a file beside it.
-- Thread tree in this environment: thread-parent-1 has a sub-agent (thread-sub-3, which has its own
-- reviewer, thread-review-4) and a fork (thread-fork-5). thread-child-2 was delegated by a thread in
-- another environment and has no parent here. It belongs to the docs project; the rest to the shop.
create table orchestration_v2_projection_threads (thread_id text primary key, payload_json text not null);
create table projection_projects (project_id text primary key, title text not null, workspace_root text not null);
insert into projection_projects values
  ('project-shop', 'Shop', '/work/shop'),
  ('project-docs', 'Release docs', '/work/release-docs');
create table orchestration_v2_projection_messages (message_id text primary key, thread_id text not null, role text not null, payload_json text not null, created_at text not null);
insert into orchestration_v2_projection_threads values
  ('thread-parent-1', '{"projectId":"project-shop","title":"Release notes","branch":"main","createdAt":"2026-12-01T09:00:00.000Z","lineage":{"parentThreadId":null,"relationshipToParent":null,"rootThreadId":"thread-parent-1"}}'),
  ('thread-child-2', '{"projectId":"project-docs","title":"Draft changelog","worktreePath":"/work/demo-wt","branch":"changelog","createdAt":"2026-12-01T09:30:00.000Z","delegatedFrom":{"environmentId":"00000000-0000-4000-8000-00000000000b","threadId":"thread-remote-9","title":"Weekly release"},"lineage":{"parentThreadId":null,"relationshipToParent":null,"rootThreadId":"thread-child-2"}}'),
  ('thread-sub-3', '{"projectId":"project-shop","title":"Collect merged pull requests","createdAt":"2026-12-01T09:10:00.000Z","lineage":{"parentThreadId":"thread-parent-1","relationshipToParent":"subagent","rootThreadId":"thread-parent-1"}}'),
  ('thread-review-4', '{"projectId":"project-shop","title":"Review the list","createdAt":"2026-12-01T09:20:00.000Z","lineage":{"parentThreadId":"thread-sub-3","relationshipToParent":"subagent","rootThreadId":"thread-parent-1"}}'),
  ('thread-fork-5', '{"projectId":"project-shop","title":"Release notes, shorter","createdAt":"2026-12-01T09:40:00.000Z","lineage":{"parentThreadId":"thread-parent-1","relationshipToParent":"fork","rootThreadId":"thread-parent-1"}}');
insert into orchestration_v2_projection_messages values
  ('message-1', 'thread-parent-1', 'user', '{"text":"Ship the release notes today.","createdBy":"user","createdAt":"2026-12-01T09:00:01.000Z"}', '2026-12-01T09:00:01.000Z'),
  ('message-2', 'thread-parent-1', 'assistant', '{"text":"Drafted them.\nTwo sections: fixes and features.","createdBy":"agent","createdAt":"2026-12-01T09:05:00.000Z"}', '2026-12-01T09:05:00.000Z'),
  ('message-3', 'thread-parent-1', 'user', '{"text":"[quote](t3-citation://x?text=Two%20sections&comment=Make%20it%20three) please","createdBy":"user","createdAt":"2026-12-01T09:06:00.000Z","attachments":[{"type":"image","name":"screenshot.png"}]}', '2026-12-01T09:06:00.000Z'),
  ('message-4', 'thread-child-2', 'user', '{"text":"Write the changelog from the merged pull requests.","createdBy":"agent","createdAt":"2026-12-01T09:30:01.000Z"}', '2026-12-01T09:30:01.000Z'),
  ('message-5', 'thread-child-2', 'assistant', '{"text":"Changelog written.","createdBy":"agent","createdAt":"not-a-time"}', '2026-12-01T09:31:00.000Z'),
  ('message-6', 'thread-sub-3', 'user', '{"text":"List the pull requests merged this week.","createdBy":"agent","createdAt":"2026-12-01T09:10:01.000Z"}', '2026-12-01T09:10:01.000Z'),
  ('message-7', 'thread-sub-3', 'assistant', '{"text":"Seven pull requests.","createdBy":"agent","createdAt":"2026-12-01T09:15:00.000Z"}', '2026-12-01T09:15:00.000Z'),
  ('message-8', 'thread-review-4', 'user', '{"text":"Check the list is complete.","createdBy":"agent","createdAt":"2026-12-01T09:20:01.000Z"}', '2026-12-01T09:20:01.000Z'),
  ('message-9', 'thread-review-4', 'assistant', '{"text":"Complete.","createdBy":"agent","createdAt":"2026-12-01T09:21:00.000Z"}', '2026-12-01T09:21:00.000Z'),
  ('message-10', 'thread-fork-5', 'user', '{"text":"Make it shorter.","createdBy":"user","createdAt":"2026-12-01T09:40:01.000Z"}', '2026-12-01T09:40:01.000Z');
