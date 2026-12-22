use nibiru_std::cw::{
    entry_point, Attribute, DepsMut, Empty, Env, Event, MessageInfo, Response,
    StdResult,
};
use nibiru_std::events::{
    EventAttributeKey, EventAttributeValue, EventAttributes,
};
use serde::Deserialize;

#[derive(Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ExecuteMsg {
    RawDuplicate {},
    RawTrimmed {},
    RawInvalid {},
    Builder {},
}

#[entry_point]
pub fn instantiate(
    _: DepsMut,
    _: Env,
    _: MessageInfo,
    _: Empty,
) -> StdResult<Response> {
    Ok(Response::new())
}

#[entry_point]
pub fn execute(
    _: DepsMut,
    _: Env,
    _: MessageInfo,
    msg: ExecuteMsg,
) -> StdResult<Response> {
    Ok(match msg {
        ExecuteMsg::RawDuplicate {} => raw_response("label", "first"),
        ExecuteMsg::RawTrimmed {} => raw_response(" label ", " first "),
        ExecuteMsg::RawInvalid {} => raw_response("label", " "),
        ExecuteMsg::Builder {} => builder_response(),
    })
}

fn raw_response(first_key: &str, first_value: &str) -> Response {
    let attrs = [
        Attribute::new(first_key, first_value),
        Attribute::new("alpha", "middle"),
        Attribute::new("label", "second"),
    ];
    Response::new()
        .add_attributes(attrs.clone())
        .add_event(Event::new("event-attributes-fixture").add_attributes(attrs))
}

fn builder_response() -> Response {
    fn attributes() -> EventAttributes {
        let mut builder = EventAttributes::new();
        for (key, value) in [
            (" label ", " first "),
            ("alpha", "middle"),
            ("label", "second"),
        ] {
            builder.set(
                EventAttributeKey::new(key).expect("fixture key is valid"),
                EventAttributeValue::new(value).expect("fixture value is valid"),
            );
        }
        builder
    }

    attributes()
        .into_response()
        .add_event(attributes().into_event("event-attributes-fixture"))
}
