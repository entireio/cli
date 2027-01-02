// Identify unsupported variants by their public source name only. Never decode
// or export their opaque byte fields.
fn entire_variant(item: Option<&crate::item_wire::Item>) -> &'static str {
    use crate::item_wire::Value::*;
    match item.and_then(|item| item.value.as_ref()) {
        Some(HookPrompt(_)) => "hook_prompt",
        Some(FunctionCallOutput(_)) => "function_call_output",
        Some(Plan(_)) => "plan",
        Some(Mcp(_)) => "mcp",
        Some(DynamicTool(_)) => "dynamic_tool",
        Some(CollabAgent(_)) => "collab_agent",
        Some(SubAgent(_)) => "subagent",
        Some(WebSearch(_)) => "web_search",
        Some(ImageView(_)) => "image_view",
        Some(Sleep(_)) => "sleep",
        Some(ImageGeneration(_)) => "image_generation",
        Some(EnterReview(_)) => "enter_review",
        Some(ExitReview(_)) => "exit_review",
        Some(Compaction(_)) => "compaction",
        Some(Command(_)) => "command",
        Some(UserMessage(_)) => "user_message",
        _ => "unknown",
    }
}
