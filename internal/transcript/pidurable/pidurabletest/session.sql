PRAGMA foreign_keys=OFF;
BEGIN TRANSACTION;
CREATE TABLE durable_schema (
			singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
			version INTEGER NOT NULL CHECK (version >= 0)
		) STRICT;
INSERT INTO durable_schema VALUES(1,3);
CREATE TABLE durable_metadata (
			singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
			next_id TEXT NOT NULL,
			next_seq INTEGER NOT NULL
		) STRICT;
INSERT INTO durable_metadata VALUES(1,'34',16);
CREATE TABLE record_ids (
			id INTEGER PRIMARY KEY,
			record_type TEXT NOT NULL CHECK (record_type IN ('conversation', 'entry', 'task', 'submission', 'document'))
		) STRICT;
INSERT INTO record_ids VALUES(1,'conversation');
INSERT INTO record_ids VALUES(2,'document');
INSERT INTO record_ids VALUES(3,'document');
INSERT INTO record_ids VALUES(4,'document');
INSERT INTO record_ids VALUES(5,'document');
INSERT INTO record_ids VALUES(6,'document');
INSERT INTO record_ids VALUES(7,'entry');
INSERT INTO record_ids VALUES(8,'entry');
INSERT INTO record_ids VALUES(9,'entry');
INSERT INTO record_ids VALUES(10,'entry');
INSERT INTO record_ids VALUES(11,'entry');
INSERT INTO record_ids VALUES(12,'entry');
INSERT INTO record_ids VALUES(13,'entry');
INSERT INTO record_ids VALUES(14,'entry');
INSERT INTO record_ids VALUES(15,'entry');
INSERT INTO record_ids VALUES(16,'entry');
INSERT INTO record_ids VALUES(17,'entry');
INSERT INTO record_ids VALUES(18,'entry');
INSERT INTO record_ids VALUES(19,'entry');
INSERT INTO record_ids VALUES(20,'conversation');
INSERT INTO record_ids VALUES(21,'document');
INSERT INTO record_ids VALUES(22,'document');
INSERT INTO record_ids VALUES(23,'document');
INSERT INTO record_ids VALUES(24,'document');
INSERT INTO record_ids VALUES(25,'document');
INSERT INTO record_ids VALUES(26,'entry');
INSERT INTO record_ids VALUES(27,'conversation');
INSERT INTO record_ids VALUES(28,'document');
INSERT INTO record_ids VALUES(29,'document');
INSERT INTO record_ids VALUES(30,'document');
INSERT INTO record_ids VALUES(31,'document');
INSERT INTO record_ids VALUES(32,'document');
INSERT INTO record_ids VALUES(33,'entry');
CREATE TABLE conversations (
			id INTEGER PRIMARY KEY,
			owner_conversation_id INTEGER,
			owner_task_id INTEGER,
			record TEXT NOT NULL CHECK (json_valid(record))
		) STRICT;
INSERT INTO conversations VALUES(1,NULL,NULL,'{"id":1}');
INSERT INTO conversations VALUES(20,NULL,NULL,'{"id":20}');
INSERT INTO conversations VALUES(27,NULL,NULL,'{"id":27,"parent":{"conversationId":1,"at":11}}');
CREATE TABLE entries (
			id INTEGER PRIMARY KEY,
			conversation_id INTEGER NOT NULL,
			head INTEGER,
			commit_seq INTEGER NOT NULL,
			record TEXT NOT NULL CHECK (json_valid(record))
		) STRICT;
INSERT INTO entries VALUES(7,1,NULL,2,'{"model":[{"role":"system","content":"","timestamp":1798268401000}],"kind":"pi.system","id":7,"conversationId":1}');
INSERT INTO entries VALUES(8,1,NULL,3,'{"model":[{"role":"user","content":[{"type":"text","text":"Add a hello function to main.go"}],"timestamp":1798268402000}],"kind":"pi.user","id":8,"conversationId":1}');
INSERT INTO entries VALUES(9,1,NULL,4,'{"model":[{"role":"assistant","content":[{"type":"thinking","thinking":"I should write main.go."},{"type":"text","text":"Writing main.go."},{"type":"toolCall","id":"call_write_1","name":"write","arguments":{"path":"main.go","content":"package main\n\nfunc hello() string { return \"hello\" }\n"}}],"api":"anthropic-messages","provider":"anthropic","model":"claude-sonnet-5-5","usage":{"input":120,"output":40,"cacheRead":1000,"cacheWrite":200,"totalTokens":1360,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"toolUse","timestamp":1798268403000}],"kind":"pi.assistant","id":9,"conversationId":1}');
INSERT INTO entries VALUES(10,1,NULL,5,'{"model":[{"role":"toolResult","toolCallId":"call_write_1","toolName":"write","content":[{"type":"text","text":"Wrote main.go"}],"isError":false,"timestamp":1798268404000}],"data":{"diagnostics":[]},"kind":"pi.tool-result","id":10,"conversationId":1}');
INSERT INTO entries VALUES(11,1,NULL,6,'{"model":[{"role":"assistant","content":[{"type":"text","text":"Added hello() to main.go."}],"api":"anthropic-messages","provider":"anthropic","model":"claude-sonnet-5-5","usage":{"input":30,"output":12,"cacheRead":1200,"cacheWrite":0,"totalTokens":1242,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":1798268405000}],"kind":"pi.assistant","id":11,"conversationId":1}');
INSERT INTO entries VALUES(12,1,11,7,'{"model":[{"role":"user","content":[{"type":"text","text":"The conversation history before this point was compacted into the following summary:\n\n<summary>\nThe user asked for hello() in main.go; it was written.\n</summary>"}],"timestamp":1798268406000}],"data":{"reason":"manual"},"kind":"pi.compaction","id":12,"conversationId":1,"head":11}');
INSERT INTO entries VALUES(13,1,NULL,8,'{"model":[{"role":"user","content":[{"type":"text","text":"Now add a test for it"}],"timestamp":1798268407000}],"kind":"pi.user","id":13,"conversationId":1}');
INSERT INTO entries VALUES(14,1,NULL,9,'{"model":[{"role":"assistant","content":[{"type":"toolCall","id":"call_edit_1","name":"edit","arguments":{"path":"main_test.go","oldText":"","newText":"package main\n"}}],"api":"anthropic-messages","provider":"anthropic","model":"claude-sonnet-5-5","usage":{"input":50,"output":20,"cacheRead":1300,"cacheWrite":0,"totalTokens":1370,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"toolUse","timestamp":1798268408000}],"kind":"pi.assistant","id":14,"conversationId":1}');
INSERT INTO entries VALUES(15,1,NULL,10,'{"model":[{"role":"toolResult","toolCallId":"call_edit_1","toolName":"edit","content":[{"type":"text","text":"Edited main_test.go"}],"isError":false,"timestamp":1798268409000}],"data":{"diagnostics":[]},"kind":"pi.tool-result","id":15,"conversationId":1}');
INSERT INTO entries VALUES(16,1,16,11,'{"kind":"pi.reset","id":16,"conversationId":1,"head":16}');
INSERT INTO entries VALUES(17,1,17,12,'{"model":[{"role":"user","content":[{"type":"text","text":"Continue from: hello() and its test exist."}],"timestamp":1798268410000}],"kind":"pi.reset","id":17,"conversationId":1,"head":17}');
INSERT INTO entries VALUES(18,1,NULL,13,'{"model":[{"role":"user","content":[{"type":"text","text":"Thanks, that''s all"}],"timestamp":1798268411000}],"kind":"pi.user","id":18,"conversationId":1}');
INSERT INTO entries VALUES(19,1,NULL,14,'{"model":[{"role":"assistant","content":[{"type":"text","text":"You''re welcome."}],"api":"anthropic-messages","provider":"anthropic","model":"claude-sonnet-5-5","usage":{"input":10,"output":5,"cacheRead":1400,"cacheWrite":0,"totalTokens":1415,"cost":{"input":0,"output":0,"cacheRead":0,"cacheWrite":0,"total":0}},"stopReason":"stop","timestamp":1798268412000}],"kind":"pi.assistant","id":19,"conversationId":1}');
INSERT INTO entries VALUES(26,20,NULL,15,'{"model":[{"role":"user","content":[{"type":"text","text":"SIDE CONVERSATION PROMPT"}],"timestamp":1798268413000}],"kind":"pi.user","id":26,"conversationId":20}');
INSERT INTO entries VALUES(33,27,NULL,15,'{"model":[{"role":"user","content":[{"type":"text","text":"FORKED CONVERSATION PROMPT"}],"timestamp":1798268414000}],"kind":"pi.user","id":33,"conversationId":27}');
CREATE TABLE submissions (
			id INTEGER PRIMARY KEY,
			conversation_id INTEGER NOT NULL,
			request_id TEXT,
			status TEXT NOT NULL CHECK (status IN ('queued', 'placed', 'done', 'unanswered')),
			record TEXT NOT NULL CHECK (json_valid(record))
		) STRICT;
CREATE TABLE documents (
			id INTEGER PRIMARY KEY,
			kind TEXT NOT NULL,
			family INTEGER NOT NULL CHECK (family IN (0, 1)),
			key_value TEXT NOT NULL,
			scope_kind TEXT NOT NULL CHECK (scope_kind IN ('session', 'conversation', 'task')),
			owner_id INTEGER NOT NULL,
			created_at INTEGER NOT NULL,
			retired_at INTEGER,
			record TEXT NOT NULL CHECK (json_valid(record))
		) STRICT;
INSERT INTO documents VALUES(2,'pi.live',0,'','conversation',1,1,NULL,'{"id":2,"kind":"pi.live","scope":{"kind":"conversation","conversationId":1},"history":"latest","fork":"initial","createdAt":1}');
INSERT INTO documents VALUES(3,'pi.inbox',0,'','conversation',1,1,NULL,'{"id":3,"kind":"pi.inbox","scope":{"kind":"conversation","conversationId":1},"history":"latest","fork":"initial","createdAt":1}');
INSERT INTO documents VALUES(4,'pi.usage',0,'','conversation',1,1,NULL,'{"id":4,"kind":"pi.usage","scope":{"kind":"conversation","conversationId":1},"history":"latest","fork":"initial","createdAt":1}');
INSERT INTO documents VALUES(5,'pi.provider',0,'','conversation',1,1,NULL,'{"id":5,"kind":"pi.provider","scope":{"kind":"conversation","conversationId":1},"history":"latest","fork":"initial","createdAt":1}');
INSERT INTO documents VALUES(6,'pi.agent',0,'','conversation',1,1,NULL,'{"id":6,"kind":"pi.agent","scope":{"kind":"conversation","conversationId":1},"history":"rewindable","fork":"asOf","createdAt":1}');
INSERT INTO documents VALUES(21,'pi.live',0,'','conversation',20,15,NULL,'{"id":21,"kind":"pi.live","scope":{"kind":"conversation","conversationId":20},"history":"latest","fork":"initial","createdAt":15}');
INSERT INTO documents VALUES(22,'pi.inbox',0,'','conversation',20,15,NULL,'{"id":22,"kind":"pi.inbox","scope":{"kind":"conversation","conversationId":20},"history":"latest","fork":"initial","createdAt":15}');
INSERT INTO documents VALUES(23,'pi.usage',0,'','conversation',20,15,NULL,'{"id":23,"kind":"pi.usage","scope":{"kind":"conversation","conversationId":20},"history":"latest","fork":"initial","createdAt":15}');
INSERT INTO documents VALUES(24,'pi.provider',0,'','conversation',20,15,NULL,'{"id":24,"kind":"pi.provider","scope":{"kind":"conversation","conversationId":20},"history":"latest","fork":"initial","createdAt":15}');
INSERT INTO documents VALUES(25,'pi.agent',0,'','conversation',20,15,NULL,'{"id":25,"kind":"pi.agent","scope":{"kind":"conversation","conversationId":20},"history":"rewindable","fork":"asOf","createdAt":15}');
INSERT INTO documents VALUES(28,'pi.agent',0,'','conversation',27,15,NULL,'{"id":28,"kind":"pi.agent","scope":{"kind":"conversation","conversationId":27},"history":"rewindable","fork":"asOf","createdAt":15}');
INSERT INTO documents VALUES(29,'pi.live',0,'','conversation',27,15,NULL,'{"id":29,"kind":"pi.live","scope":{"kind":"conversation","conversationId":27},"history":"latest","fork":"initial","createdAt":15}');
INSERT INTO documents VALUES(30,'pi.inbox',0,'','conversation',27,15,NULL,'{"id":30,"kind":"pi.inbox","scope":{"kind":"conversation","conversationId":27},"history":"latest","fork":"initial","createdAt":15}');
INSERT INTO documents VALUES(31,'pi.usage',0,'','conversation',27,15,NULL,'{"id":31,"kind":"pi.usage","scope":{"kind":"conversation","conversationId":27},"history":"latest","fork":"initial","createdAt":15}');
INSERT INTO documents VALUES(32,'pi.provider',0,'','conversation',27,15,NULL,'{"id":32,"kind":"pi.provider","scope":{"kind":"conversation","conversationId":27},"history":"latest","fork":"initial","createdAt":15}');
CREATE TABLE document_revisions (
			document_id INTEGER NOT NULL,
			seq INTEGER NOT NULL,
			kind TEXT NOT NULL CHECK (kind IN ('base', 'delta')),
			version INTEGER NOT NULL,
			content TEXT NOT NULL CHECK (json_valid(content)),
			PRIMARY KEY (document_id, seq)
		) STRICT;
INSERT INTO document_revisions VALUES(2,1,'base',4,'{}');
INSERT INTO document_revisions VALUES(3,1,'base',1,'{"items":[]}');
INSERT INTO document_revisions VALUES(4,1,'base',1,'{"models":{},"tools":{}}');
INSERT INTO document_revisions VALUES(5,1,'base',1,'{"sessionId":"01a2bdca-6e67-77cd-8312-fb314d39ab23"}');
INSERT INTO document_revisions VALUES(6,1,'base',1,'{"model":{"provider":"anthropic","modelId":"claude-sonnet-5-5"}}');
INSERT INTO document_revisions VALUES(21,15,'base',4,'{}');
INSERT INTO document_revisions VALUES(22,15,'base',1,'{"items":[]}');
INSERT INTO document_revisions VALUES(23,15,'base',1,'{"models":{},"tools":{}}');
INSERT INTO document_revisions VALUES(24,15,'base',1,'{"sessionId":"01a2bdca-6e6e-77cd-8312-fb3201dbe893"}');
INSERT INTO document_revisions VALUES(25,15,'base',1,'{}');
INSERT INTO document_revisions VALUES(28,15,'base',1,'{"model":{"provider":"anthropic","modelId":"claude-sonnet-5-5"}}');
INSERT INTO document_revisions VALUES(29,15,'base',4,'{}');
INSERT INTO document_revisions VALUES(30,15,'base',1,'{"items":[]}');
INSERT INTO document_revisions VALUES(31,15,'base',1,'{"models":{},"tools":{}}');
INSERT INTO document_revisions VALUES(32,15,'base',1,'{"sessionId":"01a2bdca-6e6f-77cd-8312-fb341869ff8b"}');
CREATE TABLE IF NOT EXISTS "tasks" (
			id INTEGER PRIMARY KEY,
			conversation_id INTEGER NOT NULL,
			kind TEXT NOT NULL,
			status TEXT NOT NULL CHECK (status IN ('pending', 'running', 'waiting', 'sleeping', 'completing', 'terminal')),
			abort_requested INTEGER NOT NULL CHECK (abort_requested IN (0, 1)),
			background INTEGER NOT NULL CHECK (background IN (0, 1)),
			record TEXT NOT NULL CHECK (json_valid(record))
		) STRICT;
CREATE INDEX conversations_by_owner_conversation ON conversations (owner_conversation_id, id);
CREATE INDEX conversations_by_owner_task ON conversations (owner_task_id, id);
CREATE INDEX entries_by_conversation ON entries (conversation_id, id DESC);
CREATE INDEX entry_heads_by_conversation ON entries (conversation_id, id DESC) WHERE head IS NOT NULL;
CREATE INDEX submissions_by_request ON submissions (conversation_id, request_id);
CREATE INDEX submissions_by_conversation ON submissions (conversation_id, id);
CREATE INDEX submissions_by_status ON submissions (status, id);
CREATE INDEX documents_by_address
			ON documents (kind, scope_kind, owner_id, family, key_value, created_at DESC, retired_at);
CREATE INDEX documents_by_scope ON documents (scope_kind, owner_id, id);
CREATE INDEX documents_by_scope_kind ON documents (scope_kind, owner_id, kind, id);
CREATE INDEX document_revisions_by_kind ON document_revisions (document_id, kind, seq DESC);
CREATE INDEX tasks_by_status ON tasks (status, id);
CREATE INDEX tasks_by_conversation ON tasks (conversation_id, id);
CREATE INDEX tasks_by_kind ON tasks (kind, id);
CREATE INDEX tasks_by_abort_requested ON tasks (abort_requested, id);
CREATE INDEX tasks_by_background ON tasks (background, id);
COMMIT;
