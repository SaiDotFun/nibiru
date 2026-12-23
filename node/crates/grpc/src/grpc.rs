use axum::extract::State;
use axum::response::IntoResponse;
use axum::Router;
use bytes::{Buf, BufMut, Bytes};
use tokio::net::TcpListener;
use tonic::codec::{Codec, DecodeBuf, Decoder, EncodeBuf, Encoder};
use tonic::metadata::MetadataValue;
use tonic::server::{Grpc, UnaryService};
use tonic::{Request, Response, Status};

use crate::methods::{by_path, Method};
use crate::service::Service;
use crate::HEIGHT_HEADER;

/// Go's default. Its limit on responses is the largest `i32`.
const MAX_REQUEST: usize = 10 << 20;

/// Serves gRPC until `stop` resolves, then finishes the running requests.
pub async fn serve_grpc(
    service: Service,
    listener: TcpListener,
    stop: impl std::future::Future<Output = ()>,
) -> Result<(), tonic::transport::Error> {
    let router = Router::new().fallback(answer).with_state(service);
    tonic::transport::Server::builder()
        .max_concurrent_streams(100)
        .add_routes(router.into())
        .serve_with_incoming_shutdown(
            tonic::transport::server::TcpIncoming::from(listener).with_nodelay(Some(true)),
            stop,
        )
        .await
}

async fn answer(
    State(service): State<Service>,
    request: axum::extract::Request,
) -> axum::response::Response {
    let path = request.uri().path();
    let Some(method) = by_path(path) else {
        return Status::unimplemented(format!("unknown method {path}"))
            .into_http::<tonic::body::Body>()
            .into_response();
    };
    Grpc::new(Raw)
        .max_decoding_message_size(MAX_REQUEST)
        .unary(Call { service, method }, request)
        .await
        .into_response()
}

struct Call {
    service: Service,
    method: &'static Method,
}

impl UnaryService<Bytes> for Call {
    type Response = Bytes;
    type Future = std::pin::Pin<
        Box<dyn std::future::Future<Output = Result<Response<Bytes>, Status>> + Send>,
    >;

    fn call(&mut self, request: Request<Bytes>) -> Self::Future {
        let (service, method) = (self.service.clone(), self.method);
        Box::pin(async move {
            let height = match request.metadata().get(HEIGHT_HEADER) {
                Some(value) => Some(String::from_utf8_lossy(value.as_bytes()).into_owned()),
                None => None,
            };
            let read = async { Ok(request.into_inner()) };
            let reply = service.run(method, height, read, Ok).await?;
            let mut response = Response::new(reply.body);
            let height = MetadataValue::from(reply.height);
            response.metadata_mut().insert(HEIGHT_HEADER, height);
            Ok(response)
        })
    }
}

/// Moves messages without decoding them.
#[derive(Clone, Copy, Default)]
pub(crate) struct Raw;

impl Codec for Raw {
    type Encode = Bytes;
    type Decode = Bytes;
    type Encoder = Self;
    type Decoder = Self;
    fn encoder(&mut self) -> Self {
        Self
    }
    fn decoder(&mut self) -> Self {
        Self
    }
}

impl Encoder for Raw {
    type Item = Bytes;
    type Error = Status;
    fn encode(&mut self, item: Bytes, out: &mut EncodeBuf<'_>) -> Result<(), Status> {
        out.put(item);
        Ok(())
    }
}

impl Decoder for Raw {
    type Item = Bytes;
    type Error = Status;
    fn decode(&mut self, buf: &mut DecodeBuf<'_>) -> Result<Option<Bytes>, Status> {
        Ok(Some(buf.copy_to_bytes(buf.remaining())))
    }
}
