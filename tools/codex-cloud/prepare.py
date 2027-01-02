"""Prepare a disposable Codex source tree for history, completion notifications and explicit TUI creation."""
from pathlib import Path
import sys

root = Path(sys.argv[1]) / "codex-rs"
if 'version = "0.179.0"' not in (root / "Cargo.toml").read_text():
    sys.exit("Expected Codex rust-v0.179.0")
auth = root / "app-server-client/src/cloud_backend/auth.rs"
source = auth.read_text()
anchor = "    let client = cloud::Client::new(&factory, ORIGIN, credentials)?;\n"
if source.count(anchor) != 1 or "entire_history" in source:
    sys.exit("Expected clean Codex Cloud client")
bridge = Path(__file__).with_name("history.rs").read_text()
guard = """
    if std::env::args_os().nth(1).as_deref() == Some(std::ffi::OsStr::new("--entire-cloud-create")) {
        let env = std::env::var("ENTIRE_CLOUD_ENV")?;
        if env.trim().is_empty() { bail!("Expected a saved environment"); }
        let created = client.prewarm_thread(None, None, Some(cloud::EnvironmentSelection::Saved(env))).await?;
        println!("{}",created.thread.id);
        std::process::exit(0);
    }
    if std::env::var_os("ENTIRE_CLOUD_THREAD").is_some() {
        use std::io::{IsTerminal, Write};
        if std::io::stdout().is_terminal() { bail!("Pipe directly into the Entire importer"); }
        if std::env::args_os().nth(1).as_deref() == Some(std::ffi::OsStr::new("--entire-cloud-watch")) {
            entire_watch(&client).await?;
        } else {
            entire_history(&client).await?;
        }
        std::io::stdout().flush()?;
        std::process::exit(0);
    }
"""


# The public CLI rejects this flag. Even a mistaken path to the stock binary
# must never submit a prompt. Keep the ordinary Codex login and policy loader.
main = root / "exec/src/main.rs"
entry = "let inner = parse_cli(std::env::args_os())?;"
replacement = """
        let args: Vec<_> = std::env::args_os().collect();
        if args.len() != 2 || (args[1] != "--entire-cloud-history" && args[1] != "--entire-cloud-watch" && args[1] != "--entire-cloud-create") {
            anyhow::bail!("Dedicated history reader. Use --entire-cloud-history");
        }
        let thread = if args[1] == "--entire-cloud-create" { "00000000-0000-0000-0000-000000000000".to_owned() } else { std::env::var("ENTIRE_CLOUD_THREAD")? };
        let inner = parse_cli(["codex-exec","--cloud","--json","resume",&thread,"history"].map(OsString::from))?;
"""
if main.read_text().count(entry) != 1:
    sys.exit("Unrecognized Codex entry point")
history = root / "cloud-client/src/history.rs"
original = history.read_text()
field = "pub struct HistoryItem {"
init = "Ok(HistoryItem {"
if original.count(field) != 1 or original.count(init) != 1:
    sys.exit("Unrecognized Codex history format")
tagged = original.replace(field, field + "\n    pub entire_variant: &'static str,")
tagged = tagged.replace(init, init + "\n                entire_variant: entire_variant(entry.item.as_ref()),")
history.write_text(tagged + "\n" + Path(__file__).with_name("kind.rs").read_text())
main.write_text(main.read_text().replace(entry, replacement))
auth.write_text(source.replace(anchor, anchor + guard) + "\n" + bridge)
