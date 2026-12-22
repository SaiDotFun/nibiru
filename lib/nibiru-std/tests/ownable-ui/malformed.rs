use nibiru_std::ownable::PermPolicy;

#[derive(PermPolicy)]
enum Msg {
    #[perms(owner_or_any(sai_oper))]
    Malformed,
}

fn main() {}
