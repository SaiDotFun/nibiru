use nibiru_std::ownable::PermPolicy;

#[derive(PermPolicy)]
#[perms(namespace = "Admin")]
enum Msg {
    #[perms(owner_or_any())]
    OwnerOnly,
}

fn main() {}
