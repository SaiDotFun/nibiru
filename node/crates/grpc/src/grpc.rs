use std::pin::Pin;
use std::sync::Arc;
use std::task::{Context, Poll};
use std::time::Duration;

use axum::extract::State;
use axum::response::IntoResponse;
use axum::Router;
use bytes::{Buf, BufMut, Bytes};
use futures_util::Stream;
use tokio::io::{AsyncRead, AsyncWrite, ReadBuf};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::{OwnedSemaphorePermit, Semaphore};
use tokio_io_timeout::TimeoutStream;
use tonic::codec::{Codec, DecodeBuf, Decoder, EncodeBuf, Encoder};
use tonic::metadata::MetadataValue;
use tonic::server::{Grpc, UnaryService};
use tonic::transport::server::Connected;
use tonic::{Request, Response, Status};

use crate::methods::{by_path, Method};
use crate::service::Service;
use crate::HEIGHT_HEADER;

/// Go's default. Its limit on responses is the largest `i32`.
const MAX_REQUEST: usize = 10 << 20;

/// How often to check that a client is still there.
const PING: Duration = Duration::from_secs(60);

/// Serves gRPC until `stop` resolves, then finishes the running requests. More
/// connections than `max_connections` wait.
pub async fn serve_grpc(
    service: Service,
    listener: TcpListener,
    max_connections: usize,
    stop: impl std::future::Future<Output = ()>,
) -> Result<(), tonic::transport::Error> {
    let time = service.timeout();
    let router = Router::new().fallback(answer).with_state(service);
    tonic::transport::Server::builder()
        .max_concurrent_streams(100)
        // Also covers a client that sends its request slowly.
        .timeout(time * 2)
        .http2_keepalive_interval(Some(PING))
        .add_routes(router.into())
        .serve_with_incoming_shutdown(connections(listener, max_connections), stop)
        .await
}

fn connections(
    listener: TcpListener,
    max: usize,
) -> impl Stream<Item = std::io::Result<Connection>> {
    let places = Arc::new(Semaphore::new(max));
    futures_util::stream::unfold((listener, places), |(listener, places)| async {
        let place = places.clone().acquire_owned().await.expect("never closed");
        let accepted = listener.accept().await.map(|(stream, _)| {
            let _ = stream.set_nodelay(true);
            let mut stream = TimeoutStream::new(stream);
            // A client that is there answers the pings.
            stream.set_read_timeout(Some(PING * 2));
            stream.set_write_timeout(Some(PING * 2));
            Connection { stream: Box::pin(stream), _place: place }
        });
        if accepted.is_err() {
            // Out of file descriptors, or the client left already.
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
        Some((accepted, (listener, places)))
    })
}

struct Connection {
    stream: Pin<Box<TimeoutStream<TcpStream>>>,
    _place: OwnedSemaphorePermit,
}

impl Connected for Connection {
    type ConnectInfo = ();
    fn connect_info(&self) {}
}

impl AsyncRead for Connection {
    fn poll_read(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &mut ReadBuf<'_>,
    ) -> Poll<std::io::Result<()>> {
        self.stream.as_mut().poll_read(cx, buf)
    }
}

impl AsyncWrite for Connection {
    fn poll_write(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
        buf: &[u8],
    ) -> Poll<std::io::Result<usize>> {
        self.stream.as_mut().poll_write(cx, buf)
    }
    fn poll_flush(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<std::io::Result<()>> {
        self.stream.as_mut().poll_flush(cx)
    }
    fn poll_shutdown(
        mut self: Pin<&mut Self>,
        cx: &mut Context<'_>,
    ) -> Poll<std::io::Result<()>> {
        self.stream.as_mut().poll_shutdown(cx)
    }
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
    type Future = Pin<
        Box<dyn std::future::Future<Output = Result<Response<Bytes>, Status>> + Send>,
    >;

    fn call(&mut self, request: Request<Bytes>) -> Self::Future {
        let (service, method) = (self.service.clone(), self.method);
        Box::pin(async move {
            let height = match request.metadata().get(HEIGHT_HEADER) {
                Some(value) => Some(String::from_utf8_lossy(value.as_bytes()).into_owned()),
                None => None,
            };
            let reply = service.run(method, height, request.into_inner(), Ok).await?;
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
