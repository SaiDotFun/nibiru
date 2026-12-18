use nibiru_std::ownable::PermPolicy;

#[derive(PermPolicy)]
enum Msg {
    #[perms(nested)]
    Nested(Inner),
}

enum Inner {}

fn main() {}
