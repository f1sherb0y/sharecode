use axum::extract::{Path, State};
use axum::Json;
use base64::{engine::general_purpose::STANDARD as BASE64_STANDARD, Engine as _};
use chrono::{DateTime, Utc};
use flate2::{write::GzEncoder, Compression};
use serde_json::json;
use std::io::Write;

use super::rooms::SUPPORTED_LANGUAGES;
use crate::{
    auth::AuthUser,
    db::db_error,
    error::ApiError,
    models::DocumentUpdateRow,
    permissions::require_room_access,
    state::AppState,
    utils::time::{to_iso_string, to_iso_string_opt},
};

#[derive(sqlx::FromRow)]
struct RoomLanguageEventRow {
    action: String,
    created_at: DateTime<Utc>,
    details: serde_json::Value,
}

fn extract_language_history(
    events: &[RoomLanguageEventRow],
) -> (Option<String>, Vec<(DateTime<Utc>, String)>) {
    let valid = |value: Option<&str>| {
        value
            .filter(|lang| SUPPORTED_LANGUAGES.contains(lang))
            .map(str::to_owned)
    };
    let mut initial_language = None;
    let mut language_changes = Vec::new();
    for event in events {
        match event.action.as_str() {
            "room.created" => {
                if initial_language.is_none() {
                    initial_language = valid(event.details.get("language").and_then(|v| v.as_str()));
                }
            }
            "room.updated" => {
                let before = valid(event.details.pointer("/language/before").and_then(|v| v.as_str()));
                let after = valid(event.details.pointer("/language/after").and_then(|v| v.as_str()));
                if initial_language.is_none() {
                    initial_language = before.clone();
                }
                if let Some(after) = after {
                    if before.as_deref() != Some(after.as_str()) {
                        language_changes.push((event.created_at, after));
                    }
                }
            }
            _ => {}
        }
    }
    (initial_language, language_changes)
}

pub async fn get_playback_updates(
    State(state): State<AppState>,
    auth_user: AuthUser,
    Path(room_id): Path<String>,
) -> Result<Json<serde_json::Value>, ApiError> {
    let room = require_room_access(&state.db, &auth_user, &room_id).await?;
    if !room.can_view_playback {
        return Err(ApiError::not_found("Room not found"));
    }
    if !room.is_ended {
        return Err(ApiError::bad_request("Room has not ended yet"));
    }

    state.ws.wait_for_saved(&room_id).await?;
    let updates = sqlx::query_as::<_, DocumentUpdateRow>(
        r#"
        SELECT
            id,
            "documentId" as document_id,
            update,
            timestamp,
            "userId" as user_id
        FROM "DocumentUpdate"
        WHERE "documentId" = $1
        ORDER BY timestamp ASC, seq ASC
        "#,
    )
    .bind(&room_id)
    .fetch_all(&state.db)
    .await
    .map_err(|err| db_error(err, "Failed to load playback updates"))?;

    let language_events = sqlx::query_as::<_, RoomLanguageEventRow>(
        r#"
        SELECT
            action,
            "createdAt" as created_at,
            details
        FROM "AuditEvent"
        WHERE "roomId" = $1
          AND success = true
          AND action IN ('room.created', 'room.updated')
        ORDER BY "createdAt" ASC, id ASC
        "#,
    )
    .bind(&room_id)
    .fetch_all(&state.db)
    .await
    .map_err(|err| db_error(err, "Failed to load room language history"))?;
    let (initial_language, language_changes) = extract_language_history(&language_events);
    let language_changes_json: Vec<_> = language_changes
        .into_iter()
        .map(|(timestamp, language)| {
            json!({
                "timestamp": to_iso_string(timestamp),
                "language": language,
            })
        })
        .collect();

    if updates.is_empty() {
        return Ok(Json(json!({
            "updates": [],
            "startTime": null,
            "endTime": null,
            "duration": 0,
            "initialLanguage": initial_language,
            "languageChanges": language_changes_json,
        })));
    }

    let start_time = updates.first().map(|u| u.timestamp).unwrap();
    let end_time = updates.last().map(|u| u.timestamp).unwrap();
    let duration = (end_time - start_time).num_milliseconds() as f64 / 1000.0;

    let mut compressed_updates = Vec::with_capacity(updates.len());
    for update in updates {
        let compressed = gzip_bytes(&update.update)
            .map_err(|err| ApiError::internal(format!("Failed to compress update: {err}")))?;
        let encoded = BASE64_STANDARD.encode(compressed);
        compressed_updates.push(json!({
            "id": update.id,
            "timestamp": to_iso_string(update.timestamp),
            "update": encoded,
            "userId": update.user_id,
        }));
    }

    Ok(Json(json!({
        "updates": compressed_updates,
        "startTime": to_iso_string_opt(Some(start_time)),
        "endTime": to_iso_string_opt(Some(end_time)),
        "duration": duration,
        "initialLanguage": initial_language,
        "languageChanges": language_changes_json,
    })))
}

fn gzip_bytes(input: &[u8]) -> Result<Vec<u8>, std::io::Error> {
    let mut encoder = GzEncoder::new(Vec::new(), Compression::default());
    encoder.write_all(input)?;
    encoder.finish()
}

#[cfg(test)]
mod tests {
    use super::*;
    use chrono::TimeZone;

    #[test]
    fn extracts_initial_language_and_changes_from_audit_events() {
        let t0 = Utc.with_ymd_and_hms(2026, 9, 17, 1, 0, 0).unwrap();
        let t1 = Utc.with_ymd_and_hms(2026, 9, 17, 1, 5, 0).unwrap();
        let t2 = Utc.with_ymd_and_hms(2026, 9, 17, 1, 10, 0).unwrap();
        let t3 = Utc.with_ymd_and_hms(2026, 9, 17, 1, 15, 0).unwrap();
        let events = vec![
            RoomLanguageEventRow {
                action: "room.created".into(),
                created_at: t0,
                details: json!({"language": "python", "isPrivate": false}),
            },
            // Rename without language change should be ignored.
            RoomLanguageEventRow {
                action: "room.updated".into(),
                created_at: t1,
                details: json!({"language": {"before": "python", "after": "python"}, "nameChanged": true}),
            },
            RoomLanguageEventRow {
                action: "room.updated".into(),
                created_at: t2,
                details: json!({"language": {"before": "python", "after": "markdown"}}),
            },
            RoomLanguageEventRow {
                action: "room.updated".into(),
                created_at: t3,
                details: json!({"language": {"before": "markdown", "after": "cpp"}}),
            },
        ];
        let (initial, changes) = extract_language_history(&events);
        assert_eq!(initial.as_deref(), Some("python"));
        assert_eq!(changes, vec![(t2, "markdown".into()), (t3, "cpp".into())]);
    }

    #[test]
    fn infers_initial_language_from_first_update_when_created_event_missing() {
        let t1 = Utc.with_ymd_and_hms(2026, 9, 17, 1, 5, 0).unwrap();
        let events = vec![RoomLanguageEventRow {
            action: "room.updated".into(),
            created_at: t1,
            details: json!({"language": {"before": "python", "after": "markdown"}}),
        }];
        let (initial, changes) = extract_language_history(&events);
        assert_eq!(initial.as_deref(), Some("python"));
        assert_eq!(changes, vec![(t1, "markdown".into())]);
    }
}
