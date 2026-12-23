use axum::extract::{Request, State};
use axum::http::{header, Method as Verb, StatusCode};
use axum::response::{IntoResponse, Response};
use axum::Router;
use bytes::Bytes;
use nibiru_node_rpc::transport::{self, Limits};
use percent_encoding::percent_decode_str;
use tokio::net::TcpListener;
use tonic::{Code, Status};
use tower_http::cors::{Any, CorsLayer};

use crate::from_json::from_json;
use crate::json::to_json;
use crate::methods::{by_route, Native};
use crate::request::from_query;
use crate::service::Service;
use crate::HEIGHT_HEADER;

/// Serves REST until `stop` resolves, then gives the running requests
/// `client_time` to finish, and returns once every connection is closed.
/// `cors` is Go's `enabled-unsafe-cors`: every website can read the responses.
pub async fn serve_rest(
    service: Service,
    listener: TcpListener,
    limits: Limits,
    cors: bool,
    stop: impl std::future::Future<Output = ()>,
) {
    let mut router = Router::new().fallback(answer).with_state(service);
    if cors {
        let cors = CorsLayer::new()
            .allow_origin(Any)
            .allow_methods([Verb::GET, Verb::HEAD, Verb::POST])
            .allow_headers([header::CONTENT_TYPE]);
        router = router.layer(cors);
    }
    transport::serve_until(listener, router, limits, stop).await
}

async fn answer(State(service): State<Service>, request: Request) -> Response {
    let (parts, body) = request.into_parts();
    let head = Request::from_parts(parts.clone(), ());
    let body = transport::read_body(Request::from_parts(parts, body)).await;
    if !valid_escapes(head.uri().path()) {
        return (StatusCode::BAD_REQUEST, "400 Bad Request").into_response();
    }
    match respond(service, head, body).await {
        Ok((Some(height), json)) => {
            let height_header = format!("grpc-metadata-{HEIGHT_HEADER}");
            ([(height_header, height.to_string())], as_json(json)).into_response()
        }
        Ok((None, json)) => as_json(json).into_response(),
        Err(status) => {
            // Unlike a response, Go does not escape `<` in an error.
            let message = serde_json::Value::from(status.message());
            let code = status.code() as i32;
            let error = format!(r#"{{"code":{code},"message":{message},"details":[]}}"#);
            (http_code(status.code()), as_json(error)).into_response()
        }
    }
}

async fn respond(
    service: Service,
    head: Request<()>,
    body: Result<Bytes, String>,
) -> Result<(Option<i64>, String), Status> {
    let not_found = || Status::unimplemented("Not Implemented");
    let post = match *head.method() {
        Verb::GET => false,
        Verb::POST => true,
        _ => return Err(not_found()),
    };
    // Go also splits the path after decoding it.
    let path = percent_decode_str(head.uri().path())
        .decode_utf8()
        .map_err(|_| not_found())?;
    let (method, fields) = by_route(post, &path).ok_or_else(not_found)?;
    let height = head
        .headers()
        .get(HEIGHT_HEADER)
        .map(|v| String::from_utf8_lossy(v.as_bytes()).into_owned());
    let input = method.descriptor.input();
    let request = if post {
        body.and_then(|body| match std::str::from_utf8(&body) {
            // Go reads an empty body as an empty request.
            Ok("") => Ok(Vec::new()),
            Ok(text) => from_json(&input, text),
            Err(e) => Err(e.to_string()),
        })
    } else {
        from_query(input, &fields, head.uri().query().unwrap_or_default())
    };
    let request = request.map_err(Status::invalid_argument)?.into();
    service
        .run(method, height, request, move |reply| {
            let json = to_json(&method.descriptor.output(), &reply.body);
            // Go's REST server does not send a broadcast through gRPC.
            let height = (method.native != Some(Native::BroadcastTx)).then_some(reply.height);
            Ok((height, json.map_err(Status::unknown)?))
        })
        .await
}

/// Go's HTTP server refuses a path with a `%` that is not an escape.
fn valid_escapes(path: &str) -> bool {
    path.split('%').skip(1).all(|rest| {
        let digits = rest.as_bytes().get(..2);
        digits.is_some_and(|d| d.iter().all(u8::is_ascii_hexdigit))
    })
}

fn as_json(text: String) -> impl IntoResponse {
    ([(header::CONTENT_TYPE, "application/json")], text)
}

/// `HTTPStatusFromCode` of grpc-gateway.
fn http_code(code: Code) -> StatusCode {
    match code {
        Code::Ok => StatusCode::OK,
        Code::Cancelled => StatusCode::REQUEST_TIMEOUT,
        Code::InvalidArgument | Code::FailedPrecondition | Code::OutOfRange => {
            StatusCode::BAD_REQUEST
        }
        Code::DeadlineExceeded => StatusCode::GATEWAY_TIMEOUT,
        Code::NotFound => StatusCode::NOT_FOUND,
        Code::AlreadyExists | Code::Aborted => StatusCode::CONFLICT,
        Code::PermissionDenied => StatusCode::FORBIDDEN,
        Code::Unauthenticated => StatusCode::UNAUTHORIZED,
        Code::ResourceExhausted => StatusCode::TOO_MANY_REQUESTS,
        Code::Unimplemented => StatusCode::NOT_IMPLEMENTED,
        Code::Unavailable => StatusCode::SERVICE_UNAVAILABLE,
        Code::Unknown | Code::Internal | Code::DataLoss => StatusCode::INTERNAL_SERVER_ERROR,
    }
}
