// Included only in a dedicated Codex 0.179.0 diagnostic build, after its normal
// auth and policy checks. Never serialize credentials or untyped item payloads.
async fn entire_history(client: &cloud::Client) -> Result<()> {
    use cloud::ItemSummary as I;
    use serde_json::json;
    let thread_id = std::env::var("ENTIRE_CLOUD_THREAD")?;
    let query = |cursor| cloud::HistoryQuery {
        cursor,
        order: cloud::HistoryOrder::Ascending,
        ..Default::default()
    };
    let mut turns = Vec::new();
    let mut cursor = None;
    let mut pages = 0;
    loop {
        pages += 1;
        if pages > 512 {
            bail!("Cloud history page limit");
        }
        let page = client
            .list_turns(&cloud::ListTurnsRequest {
                thread_id: thread_id.clone(),
                page: query(cursor),
            })
            .await?;
        if page.thread_id != thread_id {
            bail!("Cloud thread mismatch");
        }
        for entry in page.data {
            let t = entry.summary;
            if t.status != cloud::TurnStatus::Completed {
                bail!("Expected completed turns");
            }
            turns.push(json!({"id":t.id,"start":t.started_at,"end":t.completed_at}));
        }
        cursor = page.next_cursor;
        if cursor.is_none() {
            break;
        }
    }
    let mut items = Vec::new();
    let mut omitted = 0usize;
    let mut private_items = 0usize;
    loop {
        pages += 1;
        if pages > 512 {
            bail!("Cloud history page limit");
        }
        let page = client
            .list_items(&cloud::ListItemsRequest {
                thread_id: thread_id.clone(),
                turn_id: None,
                page: query(cursor),
            })
            .await?;
        if page.thread_id != thread_id {
            bail!("Cloud thread mismatch");
        }
        for entry in page.data {
            let mut row = match entry.summary {
                Some(I::UserMessage { id, content, .. }) => {
                    let mut parts = Vec::new();
                    for part in content {
                        match part {
                            cloud::UserMessageInput::Text { text, .. } => parts.push(text),
                            cloud::UserMessageInput::Mention { name, .. } => parts.push(name),
                            _ => omitted += 1,
                        }
                    }
                    json!({"id":id,"kind":"user","text":parts.join("")})
                }
                Some(I::AgentMessage {
                    id, text, phase, ..
                }) => json!({"id":id,"kind":"assistant","text":text,"phase":match phase {
                    Some(cloud::AgentMessagePhase::FinalAnswer) => "final_answer",
                    Some(cloud::AgentMessagePhase::Commentary) => "commentary",
                    _ => ""
                }}),
                Some(I::CommandExecution(c)) => json!({"id":c.id,"kind":"command",
                    "command":c.command,"cwd":c.cwd,"output":c.aggregated_output,"exit":c.exit_code,
                    "duration_ms":c.duration_ms,"status":format!("{:?}",c.status).to_lowercase()}),
                Some(I::FileChange {
                    id,
                    status,
                    changes,
                }) => {
                    let mut files = Vec::new();
                    for f in changes {
                        let (action, to) = match f.kind {
                            cloud::PatchKind::Add => ("add", None),
                            cloud::PatchKind::Delete => ("delete", None),
                            cloud::PatchKind::Update { move_path } => ("update", move_path),
                            _ => {
                                bail!("Unknown Cloud patch type");
                            }
                        };
                        files.push(json!({"path":f.path,"diff":f.diff,"action":action,"to":to}));
                    }
                    json!({"id":id,"kind":"patch","files":files,"status":format!("{status:?}").to_lowercase()})
                }
                Some(I::Reasoning { .. }) => {
                    private_items += 1;
                    continue;
                }
                None => {
                    omitted += 1;
                    json!({"kind":"unavailable","variant":entry.entire_variant})
                }
            };
            row["turn"] = json!(entry.turn_id);
            row["started_ms"] = json!(entry.started_at_ms);
            row["completed_ms"] = json!(entry.completed_at_ms);
            items.push(row);
        }
        cursor = page.next_cursor;
        if cursor.is_none() {
            break;
        }
    }
    let snapshot = json!({"version":1,"thread":thread_id,"turns":turns,"items":items,"omitted":omitted,"private_items":private_items});
    serde_json::to_writer(std::io::stdout().lock(), &snapshot)?;
    Ok(())
}

// A live connection is a wake-up signal, not an authoritative transcript.
// Only send completed turn IDs to the launcher. No output deltas or requests.
async fn entire_watch(client: &cloud::Client) -> Result<()> {
    use futures::StreamExt;
    use std::io::Write;
    let id = std::env::var("ENTIRE_CLOUD_THREAD")?;
    let mut events = client.attach(&id).await?;
    println!("ready");
    std::io::stdout().flush()?;
    while let Some(event) = events.next().await {
        if let cloud::Event::Transcript(event) = event? {
            if event.thread_id != id {
                continue;
            }
            if let cloud::TranscriptUpdate::TurnCompleted(turn) = event.update {
                if turn.status != cloud::TurnStatus::Completed {
                    bail!("Cloud turn did not complete successfully");
                }
                println!("{}", serde_json::to_string(&turn.id)?);
                std::io::stdout().flush()?;
            }
        }
    }
    bail!("Cloud subscription ended");
}
