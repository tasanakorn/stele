//! `stele stylos` surface. Inspects the local node's zenoh interconnect via
//! the same transient peer used by `stele mail`: `status` summarizes the
//! connection and the local node, `nodes` enumerates every reachable node in
//! the realm (the active-node list).

use clap::Subcommand;

use crate::commands::mail::MailConn;
use crate::stylos_client::StylosClient;

#[derive(Subcommand)]
pub enum StylosCommands {
    #[command(about = "Show local stylos connection + this node's identity")]
    Status,

    #[command(about = "List active nodes reachable in the realm")]
    Nodes,
}

const EXIT_OK: i32 = 0;
const EXIT_TRANSPORT: i32 = 1;

/// Local host claim, mirroring the mail surface precedence: `STELE_HOST`
/// override, else the resolved connection host. Used to flag which reachable
/// node is this machine's.
fn local_host(conn: &MailConn) -> Option<String> {
    std::env::var("STELE_HOST")
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .or_else(|| conn.host.clone())
}

fn str_field<'a>(v: &'a serde_json::Value, key: &str) -> &'a str {
    v.get(key).and_then(|x| x.as_str()).unwrap_or("")
}

fn short_zid(v: &serde_json::Value) -> String {
    str_field(v, "zid").chars().take(8).collect()
}

/// Entry point for the `Stylos` arm: open the transient peer, run the
/// subcommand, print, exit.
pub async fn run_stylos(cmd: StylosCommands, conn: MailConn, json: bool) -> i32 {
    let client = match StylosClient::open(&conn.zenoh_endpoint, &conn.realm).await {
        Ok(c) => c,
        Err(e) => {
            eprintln!("failed to open zenoh session: {}", e);
            return EXIT_TRANSPORT;
        }
    };

    let nodes = client.list_nodes().await;
    client.close().await;

    let nodes = match nodes {
        Ok(n) => n,
        Err(e) => {
            eprintln!("transport error: {}", e);
            return EXIT_TRANSPORT;
        }
    };

    let me = local_host(&conn);
    let is_local = |n: &serde_json::Value| {
        me.as_deref()
            .map(|h| str_field(n, "mailbox_host").eq_ignore_ascii_case(h))
            .unwrap_or(false)
    };

    match cmd {
        StylosCommands::Status => {
            let local = nodes.iter().find(|n| is_local(n));
            if json {
                let v = serde_json::json!({
                    "realm": conn.realm,
                    "zenoh_endpoint": conn.zenoh_endpoint,
                    "node_count": nodes.len(),
                    "local_node": local,
                });
                println!("{}", serde_json::to_string(&v).unwrap_or_default());
            } else {
                println!("realm:          {}", conn.realm);
                println!("zenoh_endpoint: {}", conn.zenoh_endpoint);
                println!("nodes visible:  {}", nodes.len());
                match local {
                    Some(n) => {
                        println!("local node:");
                        println!("  instance:       {}", str_field(n, "instance"));
                        println!("  mailbox_host:   {}", str_field(n, "mailbox_host"));
                        println!("  zid:            {}", str_field(n, "zid"));
                        println!("  mode:           {}", str_field(n, "mode"));
                        println!("  version:        {}", str_field(n, "version"));
                        println!("  stylos_version: {}", str_field(n, "stylos_version"));
                        println!("  started_at:     {}", str_field(n, "started_at"));
                    }
                    None => println!("local node:     (not found)"),
                }
            }
            EXIT_OK
        }

        StylosCommands::Nodes => {
            if json {
                let v = serde_json::json!({ "nodes": nodes });
                println!("{}", serde_json::to_string(&v).unwrap_or_default());
            } else if nodes.is_empty() {
                println!("No active nodes found.");
            } else {
                println!(
                    "{:<24}  {:<20}  {:<10}  {:<8}  VERSION",
                    "INSTANCE", "HOST", "MODE", "ZID"
                );
                println!("{}", "-".repeat(78));
                for n in &nodes {
                    let marker = if is_local(n) { " *" } else { "" };
                    println!(
                        "{:<24}  {:<20}  {:<10}  {:<8}  {}{}",
                        str_field(n, "instance"),
                        str_field(n, "mailbox_host"),
                        str_field(n, "mode"),
                        short_zid(n),
                        str_field(n, "version"),
                        marker,
                    );
                }
            }
            EXIT_OK
        }
    }
}
